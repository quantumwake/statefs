// The route answer and the ticket route agree: GET
// /api/v1/cluster/route/{id} answers a caller exactly when GET /auth/ticket
// could mint that caller a ticket for the namespace, for read or for write
// (docs/cluster/PERMISSIONS.md §3). Three checks hold the two together:
// every cell of the permission matrix, on the fake and on Postgres
// (mxRouteTicket, run by runMatrix); every set of caps on every seat of the
// matrix (TestRouteAgreesWithTheTicket); and the sessions that the ticket
// route stops for their sponsor or credential
// (TestRouteAnswer_StoppedSession).
package api_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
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

// mxRouteExceptions are the callers of the matrix that route a namespace
// for which the ticket route gives them nothing. Each is listed with its
// reason, and a rule that no longer happens fails the test.
//
// Four more cases are not cells of the matrix:
//   - a removed seat mints no ticket and gets no route, so the two agree;
//   - a running move to another group stops write tickets for a short time
//     (423). The caller keeps its access and needs the route to find the new
//     group (TestRouteAnswer_WhileANamespaceMoves);
//   - a caller that shows a ticket for the namespace routes it until the
//     ticket ends: it is the proof itself (routeticket_test.go);
//   - a bearer with no tenant_id, from before RFC-0011 v2, and a _cluster
//     seat with manage are the operator's (TestRouteAnswer_TenantWall,
//     TestRouteAnswer_StoppedSession).
var mxRouteExceptions = []struct {
	name, reason string
	applies      func(a *mxActor, n *mxNS) bool
}{
	{"operator", "the cluster token holds no identity, so it mints no ticket; it routes every namespace to run the cluster",
		func(a *mxActor, _ *mxNS) bool { return a.op }},
	{"application", "a cluster seat mints no ticket; it routes the live namespaces of the tenants it created (D-A3)",
		func(a *mxActor, n *mxNS) bool { return a.app && n.tenant == "acme" && !n.trashed }},
}

// mxRouteTicket compares the answers of one matrix run: route is 200 if and
// only if ticket.read or ticket.write is 200, for the same actor and
// situation.
func (w *mxWorld) mxRouteTicket(t *testing.T, run *mxRun) {
	t.Run("route-agrees-with-ticket", func(t *testing.T) {
		seen, cells := map[string]int{}, 0
		for _, a := range w.actors {
			for _, s := range mxSituations {
				key := a.name + "/" + s
				if _, na := mxNotApplicable[key]; na {
					continue
				}

				route, ok := run.answers[key+"/route"]
				read, okRead := run.answers[key+"/ticket.read"]
				write, okWrite := run.answers[key+"/ticket.write"]
				if !ok || !okRead || !okWrite {
					t.Errorf("%s: route or ticket was not run", key)
					continue
				}

				cells++
				n := w.ns[a.situation[s]]
				mints := read.status == http.StatusOK || write.status == http.StatusOK
				if (route.status == http.StatusOK) == mints {
					continue
				}

				excused := ""
				for _, e := range mxRouteExceptions {
					if e.applies(a, n) && route.status == http.StatusOK {
						excused = e.name
					}
				}

				if excused == "" {
					t.Errorf("%s: route %d, ticket.read %d, ticket.write %d", key, route.status, read.status, write.status)
					continue
				}

				seen[excused]++
			}
		}

		for _, e := range mxRouteExceptions {
			if seen[e.name] == 0 {
				t.Errorf("the exception %q (%s) happens in no cell; remove it", e.name, e.reason)
			}
		}

		retired := w.byName["retired"]
		route := run.answers["retired/mine/route"].status
		ticket := run.answers["retired/mine/ticket.read"].status
		if !retired.retired || route != http.StatusNotFound || ticket == http.StatusOK {
			t.Errorf("a removed seat: route %d, ticket %d, want 404 and a refusal", route, ticket)
		}

		t.Logf("route against ticket: %d cells, exceptions %v", cells, seen)
	})
}

// routeAnswer is everything of an answer that a caller can compare: the
// status, the headers without the clock, and the body.
type routeAnswer struct {
	status int
	header http.Header
	body   string
}

func routeAnswerOf(t *testing.T, ts *httptest.Server, ns, bearer string) routeAnswer {
	t.Helper()
	resp := call(t, ts, http.MethodGet, "/api/v1/cluster/route/"+ns, bearer, "")
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	h := resp.Header.Clone()
	h.Del("Date")
	return routeAnswer{status: resp.StatusCode, header: h, body: string(raw)}
}

// TestRouteAgreesWithTheTicket mints each of the 16 sets of caps for each
// seat of the matrix, and asks for a read ticket, a write ticket and the
// route in every situation. The three answers must be the oracle's, and
// the route must be 200 exactly when one ticket is. A refusal is, in full,
// the answer of a name that is not pinned. A demoted seat is the one
// exception: the route is 401 token_out_of_date, and an unpinned name
// stays 404 because the pin lookup runs before the seat.
func TestRouteAgreesWithTheTicket(t *testing.T) {
	w, _ := newMatrixFake(t)
	answer := func(path, tok string) routeAnswer {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		w.h.ServeHTTP(rec, req)
		return routeAnswer{status: rec.Code, header: rec.Header(), body: rec.Body.String()}
	}

	all := []string{auth.CapRead, auth.CapWrite, auth.CapOwn, auth.CapManage}
	none, cells, byKind := routeAnswer{}, 0, map[string]int{}
	for _, base := range w.actors {
		if base.op || base.app {
			continue
		}

		for set := 0; set < 1<<len(all); set++ {
			a := *base
			a.caps = []string{}
			for i, c := range all {
				if set&(1<<i) != 0 {
					a.caps = append(a.caps, c)
				}
			}

			w.mintFor(&a, "person")
			if none = answer("/api/v1/cluster/route/not-pinned", a.token); none.status != http.StatusNotFound {
				t.Fatalf("an unpinned name: %d %s", none.status, none.body)
			}

			for _, s := range mxSituations {
				n := w.ns[a.situation[s]]
				cell := a.name + "[" + strings.Join(a.caps, ",") + "]/" + s
				route := answer("/api/v1/cluster/route/"+n.id, a.token)
				read := answer("/auth/ticket?ns="+n.id+"&verbs=read", a.token).status
				write := answer("/auth/ticket?ns="+n.id+"&verbs=write", a.token).status
				cells++
				for op, got := range map[string]int{"route": route.status, "ticket.read": read, "ticket.write": write} {
					exp := w.mxExpect(&a, n, op)
					if got != exp.status {
						t.Errorf("%s/%s: %d, want %d [rule: %s]", cell, op, got, exp.status, exp.rule)
					}
				}

				if mints := read == http.StatusOK || write == http.StatusOK; (route.status == http.StatusOK) != mints {
					t.Errorf("%s: route %d, ticket.read %d, ticket.write %d", cell, route.status, read, write)
				}

				if route.status != http.StatusOK {
					byKind["refused"]++
					// A demoted token is 401 on a pinned name. The pin
					// lookup still answers 404 for a name that is not
					// pinned, so that answer is not this refusal.
					if a.demoted {
						if route.status != http.StatusUnauthorized || !strings.Contains(route.body, `"code":"token_out_of_date"`) {
							t.Errorf("%s: a demoted seat answers 401 token_out_of_date, got %d %s", cell, route.status, route.body)
						}

						continue
					}

					if !reflect.DeepEqual(route, none) {
						t.Errorf("%s: the refusal %+v is not the answer of an unpinned name %+v", cell, route, none)
					}

					continue
				}

				byKind["routed"]++
				if read != http.StatusOK {
					byKind["routed for a write ticket alone"]++
				}
			}
		}
	}

	for _, k := range []string{"refused", "routed", "routed for a write ticket alone"} {
		if byKind[k] == 0 {
			t.Errorf("no cell is %s; the test proves nothing about it", k)
		}
	}

	t.Logf("seats × caps × situations: %d cells, %v", cells, byKind)
}

// TestRouteAnswer_TrashGivesNoWriteRoute: the trash gives read tickets
// only. The owner's key with read still routes; its key with write and no
// read does not, and neither does it when the trash cannot be read.
func TestRouteAnswer_TrashGivesNoWriteRoute(t *testing.T) {
	ts, minter, ids, srv := tenantWallServer(t)
	pins := inmem.NewDirectory() // the trash asks it which names are pinned
	if _, err := pins.Pin(context.Background(), "owned", "g"); err != nil {
		t.Fatal(err)
	}

	trash := newFakeTrash(nil, ids, pins)
	srv.WithTrash(trash)
	key := func(caps ...string) string {
		tok, err := minter.Mint(seatClaims("m-owner", caps...), time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		return tok
	}
	check := func(when, tok string, want int) {
		t.Helper()
		got := routeAnswerOf(t, ts, "owned", tok)
		if got.status != want {
			t.Fatalf("%s: %d %s, want %d", when, got.status, got.body, want)
		}

		if none := routeAnswerOf(t, ts, "nowhere", tok); want == http.StatusNotFound && !reflect.DeepEqual(got, none) {
			t.Fatalf("%s: %+v, want the answer of an unpinned name %+v", when, got, none)
		}
	}

	check("live, write key", key("write"), http.StatusOK)
	owner := "m-owner"
	trash.deleted["owned"] = postgres.TrashRecord{Namespace: "owned", TenantID: "t-a", OwnerMembershipID: &owner, DeletedAt: time.Now().UTC()}
	check("in the trash, read key", key("read"), http.StatusOK)
	check("in the trash, write key", key("write"), http.StatusNotFound)
	delete(trash.deleted, "owned")
	trash.trashErr = errors.New("store down")
	check("the trash does not answer, write key", key("write"), http.StatusNotFound)
	check("the trash does not answer, read key", key("read"), http.StatusNotFound)
}

// movingTransfers answers one running transfer for every namespace.
type movingTransfers struct{ errTransfers }

func (movingTransfers) ActiveTransferOf(context.Context, string) (cluster.Transfer, bool, error) {
	return cluster.Transfer{ID: "tr-1"}, true, nil
}

// TestRouteAnswer_WhileANamespaceMoves is the listed exception: while a
// namespace moves to another group its writer gets no write ticket (423),
// and still gets the route, which it needs to find the group. A caller with
// no write access gets no route from the move.
func TestRouteAnswer_WhileANamespaceMoves(t *testing.T) {
	ts, minter, _, srv := tenantWallServer(t)
	srv.WithTransfers(movingTransfers{})
	for _, c := range []struct {
		seat          string
		ticket, route int
	}{{"m-owner", http.StatusLocked, http.StatusOK}, {"m-grantee", http.StatusLocked, http.StatusNotFound}} {
		tok, err := minter.Mint(seatClaims(c.seat, "write"), time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=owned&verbs=write", tok, "")
		if resp.StatusCode != c.ticket {
			t.Errorf("%s: write ticket %d, want %d", c.seat, resp.StatusCode, c.ticket)
		}

		if got := routeAnswerOf(t, ts, "owned", tok); got.status != c.route {
			t.Errorf("%s: route %d, want %d", c.seat, got.status, c.route)
		}
	}
}

func seatClaims(membership string, caps ...string) auth.Claims {
	return auth.Claims{"sub": membership, "identity": "i-" + membership, "tenant": "acme", "tenant_id": "t-a",
		"membership": membership, "caps": caps}
}

// sponsoredStore is a fakeIdentity with the three reads of the sponsor
// gates. The embedded SponsorStore is nil: no test here calls the rest.
type sponsoredStore struct {
	*fakeIdentity
	api.SponsorStore
	state                      postgres.SponsorState
	seat                       postgres.SponsorSeat
	stateOK, seatOK, live      bool
	stateErr, seatErr, liveErr error
	askedState, askedSeat      string // the membership each read was asked for
}

func (s *sponsoredStore) SponsorStateOf(_ context.Context, membershipID string) (postgres.SponsorState, bool, error) {
	s.askedState = membershipID
	return s.state, s.stateOK, s.stateErr
}

func (s *sponsoredStore) SponsorSeatStateOf(_ context.Context, membershipID string) (postgres.SponsorSeat, bool, error) {
	s.askedSeat = membershipID
	return s.seat, s.seatOK, s.seatErr
}

func (s *sponsoredStore) SponsoredCredentialLive(context.Context, string) (bool, error) {
	return s.live, s.liveErr
}

// TestRouteAnswer_StoppedSession runs each answer of the three session
// gates (sponsors.go sessionDenial) for a seat that owns the namespace and
// for an application that created its tenant. The ticket route says why it
// refuses; the route answer is, in full, the one of an unpinned name. When
// no gate refuses, the owner gets both, and the application gets the route
// and the cluster seat's 403.
func TestRouteAnswer_StoppedSession(t *testing.T) {
	const issuer = "https://idp.example.test"
	recent, old := time.Now(), time.Now().Add(-10000*time.Hour)
	boom := errors.New("store down")
	verifier, err := auth.NewOIDC([]auth.OIDCIssuer{rigTrust(issuer)}, auth.WithOIDCLogger(discard()))
	if err != nil {
		t.Fatal(err)
	}

	agent := auth.Claims{"sponsor_signin": true}
	byKey := auth.Claims{"sponsor_seat": "m-sponsor"}
	fromKey := auth.Claims{"sponsored_credential": "c-1"}
	liveState := postgres.SponsorState{Required: true, SeatLive: true, SponsorLive: true, Issuer: issuer, LastSignIn: &recent}
	liveSeat := postgres.SponsorSeat{TenantID: "t-a", Live: true, Issuer: issuer, LastSignIn: &recent}
	state := func(change func(*postgres.SponsorState)) *sponsoredStore {
		st := liveState
		change(&st)
		return &sponsoredStore{state: st, stateOK: true}
	}
	seat := func(change func(*postgres.SponsorSeat)) *sponsoredStore {
		st := liveSeat
		change(&st)
		return &sponsoredStore{seat: st, seatOK: true}
	}

	for _, c := range []struct {
		name   string
		claims auth.Claims
		store  *sponsoredStore // nil: the directory keeps no sponsors
		status int             // the ticket's refusal; 0: no gate refuses
		body   string
	}{
		{"no sponsor claim", auth.Claims{}, nil, 0, ""},
		{"agent, no sponsor store", agent, nil, 403, `{"code":"sponsor_inactive","error":"this directory cannot check this seat's sponsor"}`},
		{"agent, the store fails", agent, &sponsoredStore{stateErr: boom}, 500, `{"error":"internal error"}`},
		{"agent, no such seat", agent, &sponsoredStore{state: liveState}, 403, `{"code":"seat_retired","error":"this seat has been retired"}`},
		{"agent, seat retired", agent, state(func(s *postgres.SponsorState) { s.SeatLive = false }), 403, `{"code":"seat_retired","error":"this seat has been retired"}`},
		{"agent, sponsor gone", agent, state(func(s *postgres.SponsorState) { s.SponsorLive = false }), 403, `{"code":"sponsor_inactive","error":"this agent's sponsor no longer holds a seat in the organization"}`},
		{"agent, sponsor idle", agent, state(func(s *postgres.SponsorState) { s.LastSignIn = &old }), 403, `{"code":"sponsor_inactive","error":"this agent's sponsor has not signed in within 168h0m0s; it works again once they sign in"}`},
		{"agent, issuer not trusted", agent, state(func(s *postgres.SponsorState) { s.Issuer = "https://gone.example.test" }), 403, `{"code":"sponsor_inactive","error":"this agent's sponsor signs in through an identity provider this directory no longer trusts"}`},
		{"agent, the rule does not apply", agent, state(func(s *postgres.SponsorState) { s.Required, s.SponsorLive = false, false }), 0, ""},
		{"agent, sponsor active", agent, &sponsoredStore{state: liveState, stateOK: true}, 0, ""},

		{"key's sponsor, no sponsor store", byKey, nil, 403, `{"code":"sponsor_inactive","error":"this directory cannot check this credential's sponsor"}`},
		{"key's sponsor, the store fails", byKey, &sponsoredStore{seatErr: boom}, 500, `{"error":"internal error"}`},
		{"key's sponsor, in another tenant", byKey, seat(func(s *postgres.SponsorSeat) { s.TenantID = "t-b" }), 401, `{"error":"invalid credentials"}`},
		{"key's sponsor, no such seat", byKey, &sponsoredStore{}, 403, `{"code":"sponsor_inactive","error":"this credential's sponsor no longer holds a seat in the organization"}`},
		{"key's sponsor, seat retired", byKey, seat(func(s *postgres.SponsorSeat) { s.Live = false }), 403, `{"code":"sponsor_inactive","error":"this credential's sponsor no longer holds a seat in the organization"}`},
		{"key's sponsor, no provider binding", byKey, seat(func(s *postgres.SponsorSeat) { s.Issuer = "" }), 403, `{"code":"sponsor_inactive","error":"this credential's sponsor no longer signs in through an identity provider"}`},
		{"key's sponsor, idle", byKey, seat(func(s *postgres.SponsorSeat) { s.LastSignIn = &old }), 403, `{"code":"sponsor_inactive","error":"this credential's sponsor has not signed in within 168h0m0s; it works again once they sign in"}`},
		{"key's sponsor, active", byKey, &sponsoredStore{seat: liveSeat, seatOK: true}, 0, ""},

		{"key, no sponsor store", fromKey, nil, 403, `{"code":"credential_ended","error":"this directory cannot check this session's credential"}`},
		{"key, the store fails", fromKey, &sponsoredStore{liveErr: boom}, 500, `{"error":"internal error"}`},
		{"key, ended", fromKey, &sponsoredStore{}, 403, `{"code":"credential_ended","error":"the credential this session came from has expired or was revoked; sign in again"}`},
		{"key, live", fromKey, &sponsoredStore{live: true}, 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			ts, minter, ids, srv := tenantWallServer(t)
			srv.WithOIDC(verifier)
			if c.store != nil {
				signer, err := vault.GenerateStaticEd25519()
				if err != nil {
					t.Fatal(err)
				}

				c.store.fakeIdentity = ids
				srv.WithIdentity(c.store, signer, 0)
			}

			owner := seatClaims("m-owner", "read", "write")
			// The application's sponsor claims name tenant t-a, as the
			// rows of the fake do, so the same gate refuses both callers.
			app := auth.Claims{"sub": "app", "identity": "i-app", "kind": "application", "tenant": auth.ClusterTenantSlug, "tenant_id": "t-a", "membership": "app-m1"}
			for _, claims := range []auth.Claims{owner, app} {
				who, _ := claims["sub"].(string)
				for k, v := range c.claims {
					claims[k] = v
				}

				tok, err := minter.Mint(claims, time.Hour)
				if err != nil {
					t.Fatal(err)
				}

				resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=owned&verbs=read", tok, "")
				// The whole body: a refusal must also be the last thing the
				// route writes, with no ticket after it.
				raw, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}

				body := strings.TrimSpace(string(raw))
				route := routeAnswerOf(t, ts, "owned", tok)
				if c.store != nil && c.claims["sponsor_signin"] != nil && c.store.askedState != claims["membership"] {
					t.Fatalf("%s: the gate asked for seat %q, want the caller's own", who, c.store.askedState)
				}

				if c.store != nil && c.claims["sponsor_seat"] != nil && c.store.askedSeat != "m-sponsor" {
					t.Fatalf("%s: the gate asked for seat %q, want the sponsor's", who, c.store.askedSeat)
				}

				if c.status == 0 {
					want := http.StatusOK
					if who == "app" {
						want = http.StatusForbidden
					}

					if resp.StatusCode != want || route.status != http.StatusOK {
						t.Fatalf("%s: ticket %d %s, route %d; want %d and 200", who, resp.StatusCode, body, route.status, want)
					}

					continue
				}

				if resp.StatusCode != c.status || body != c.body {
					t.Fatalf("%s: ticket %d %s, want %d %s", who, resp.StatusCode, body, c.status, c.body)
				}

				if none := routeAnswerOf(t, ts, "nowhere", tok); none.status != http.StatusNotFound || !reflect.DeepEqual(route, none) {
					t.Fatalf("%s: route %+v, want the answer of an unpinned name %+v", who, route, none)
				}
			}
		})
	}
}

// TestRouteAnswer_ClusterSeats: a _cluster seat with manage is the
// operator's and routes every pinned namespace; its session gates still
// run. A cluster seat with read and write and no manage is confined as an
// application is.
func TestRouteAnswer_ClusterSeats(t *testing.T) {
	ts, minter, ids := tenantWallHarness(t)
	ids.owners["mine"] = [2]string{"", ""}
	for _, c := range []struct {
		name   string
		claims auth.Claims
		ns     string
		want   int
	}{
		{"manage, a pin with no tenant", auth.Claims{"caps": []string{"manage"}}, "mine", http.StatusOK},
		{"manage, a tenant's namespace", auth.Claims{"caps": []string{"manage"}}, "owned", http.StatusOK},
		{"manage, a stopped session", auth.Claims{"caps": []string{"manage"}, "sponsor_signin": true}, "owned", http.StatusNotFound},
		{"read and write, no manage", auth.Claims{"caps": []string{"read", "write"}}, "owned", http.StatusNotFound},
		{"manage with no membership", auth.Claims{"caps": []string{"manage"}, "membership": ""}, "owned", http.StatusNotFound},
		{"manage with no identity", auth.Claims{"caps": []string{"manage"}, "identity": ""}, "owned", http.StatusNotFound},
	} {
		claims := auth.Claims{"sub": "ops", "identity": "i-ops", "tenant": auth.ClusterTenantSlug, "tenant_id": "t-cluster", "membership": "m-ops"}
		for k, v := range c.claims {
			claims[k] = v
		}

		tok, err := minter.Mint(claims, time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		if got := routeAnswerOf(t, ts, c.ns, tok); got.status != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, got.status, got.body, c.want)
		}
	}
}
