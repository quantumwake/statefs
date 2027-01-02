package api_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/assertion"
)

// The rule of credentialhome.go, on the real routes: a credential acts in
// the tenant where it was made and in no other, and a refusal says the same
// thing whether or not the identity has a seat in the tenant asked for.
//
// The cells: each kind of credential × who made it (the member, an
// administrator, the operator, not recorded) × the kind of the tenant it was
// made in × the same tenant and each kind of other tenant. The fake runs
// always, Postgres when TEST_PG_DSN is set.

// homeWorld is one backend with a tenant of each kind to visit.
type homeWorld struct {
	t      *testing.T
	w      *mxWorld
	ts     *httptest.Server
	n      *int     // names made so far
	others []string // slugs: operator, self-service, two applications, _cluster
	ids    map[string]string
	appA   string // the seat of the application that made the "application" home
}

func eachHomeWorld(t *testing.T, run func(h *homeWorld)) {
	t.Run("fake", func(t *testing.T) {
		w, _ := newMatrixFake(t)
		run(newHomeWorld(t, w))
	})
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("TEST_PG_DSN") == "" {
			t.Skip("TEST_PG_DSN not set")
		}

		run(newHomeWorld(t, newMatrixPG(t)))
	})
}

func newHomeWorld(t *testing.T, w *mxWorld) *homeWorld {
	t.Helper()
	ts := httptest.NewServer(w.h)
	t.Cleanup(ts.Close)
	h := &homeWorld{t: t, w: w, ts: ts, n: new(int), ids: map[string]string{}}
	h.appA = h.application("home-app-a")
	appB := h.application("home-app-b")

	h.others = []string{
		h.tenant("other-operator", "operator", ""),
		h.tenant("other-self-service", "self-service", ""),
		h.tenant("other-same-app", "application", h.appA),
		h.tenant("other-app", "application", appB),
		"_cluster",
	}
	c, _, err := w.backend.store().TenantBySlug(context.Background(), "_cluster")
	if err != nil {
		t.Fatal(err)
	}

	h.ids["_cluster"] = c.ID
	return h
}

// in is the same world, reporting to a subtest.
func (h *homeWorld) in(t *testing.T) *homeWorld {
	sub := *h
	sub.t = t
	return &sub
}

// application seats an application in _cluster and answers its seat.
func (h *homeWorld) application(name string) string {
	h.t.Helper()
	wantStatus(h.t, opCall(h.t, h.ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster",
		fmt.Sprintf(`{"username":%q,"kind":"application"}`, name)), http.StatusOK, "seat "+name)
	ctx := context.Background()
	id, _, err := h.w.backend.store().IdentityByUsername(ctx, name)
	if err != nil {
		h.t.Fatal(err)
	}

	ms, err := h.w.backend.store().MembershipsOf(ctx, id.ID)
	if err != nil || len(ms) != 1 {
		h.t.Fatalf("%s: %d seats, %v", name, len(ms), err)
	}

	return ms[0].ID
}

// tenant makes a tenant of the kind and answers its slug.
func (h *homeWorld) tenant(slug, kind, app string) string {
	h.t.Helper()
	var madeBy *string
	if kind == "application" {
		madeBy = &app
	}

	tn, err := h.w.backend.store().CreateTenant(context.Background(), slug, slug, madeBy)
	if err != nil {
		h.t.Fatal(err)
	}

	h.ids[slug] = tn.ID
	if kind == "self-service" {
		h.w.backend.markSelfService(h.t, slug)
	}

	return slug
}

// seat gives an existing identity a seat, as an administrator there would.
func (h *homeWorld) seat(username, slug string) {
	h.t.Helper()
	ctx := context.Background()
	id, ok, err := h.w.backend.store().IdentityByUsername(ctx, username)
	if err != nil || !ok {
		h.t.Fatalf("%s: %v %v", username, ok, err)
	}

	if _, err := h.w.backend.store().AddMembership(ctx, id.ID, h.ids[slug], true, nil); err != nil {
		h.t.Fatalf("seat %s in %s: %v", username, slug, err)
	}
}

// member makes a new person in the tenant and answers its final name (a
// self-service tenant puts its own slug before it).
func (h *homeWorld) member(bearer, slug, extra string) string {
	h.t.Helper()
	*h.n++
	resp := registerKey(h.t, h.ts, bearer, "/api/v1/tenant/members?tenant="+slug, fmt.Sprintf(`{"username":"p%d"%s}`, *h.n, extra))
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("member in %s: %d %s", slug, resp.StatusCode, bodyOf(h.t, resp))
	}

	var out struct {
		Username string `json:"username"`
	}
	decode(h.t, resp, &out)
	return out.Username
}

// presented is a credential as its holder sends it.
type presented func(tenant string) string

func passwordOf(username, password string) presented {
	return func(tenant string) string {
		return fmt.Sprintf(`{"username":%q,"password":%q,"tenant":%q}`, username, password, tenant)
	}
}

func (k invitedKey) of(username string) presented {
	return func(tenant string) string {
		return fmt.Sprintf(`{"assertion":%q,"tenant":%q}`, assertion.Sign(k.priv, username, time.Now()), tenant)
	}
}

// makeCredential makes a credential of the kind for username in slug, as
// bearer ("" = the operator), and answers how it is presented.
func (h *homeWorld) makeCredential(kind, bearer, slug, username string) presented {
	h.t.Helper()
	q := "?tenant=" + slug
	post := func(path, body string) *http.Response {
		h.t.Helper()
		resp := registerKey(h.t, h.ts, bearer, path, body)
		if resp.StatusCode != http.StatusOK {
			h.t.Fatalf("%s for %s in %s: %d %s", kind, username, slug, resp.StatusCode, bodyOf(h.t, resp))
		}

		return resp
	}

	var out struct {
		Key   string `json:"key"`
		Token string `json:"token"`
	}
	k := newInvitedKey(h.t)
	switch kind {
	case "password":
		post("/api/v1/tenant/members/"+username+"/password"+q, `{"password":"pw-1"}`)
		return passwordOf(username, "pw-1")
	case "api_key":
		decode(h.t, post("/api/v1/tenant/authenticators"+q, fmt.Sprintf(`{"username":%q,"kind":"api_key","label":"l"}`, username)), &out)
		return func(tenant string) string { return fmt.Sprintf(`{"api_key":%q,"tenant":%q}`, out.Key, tenant) }
	case "public_key":
		post("/api/v1/tenant/authenticators"+q, fmt.Sprintf(`{"username":%q,"kind":"public_key","public_key":%q}`, username, k.b64))
		return k.of(username)
	case "enrolled key":
		decode(h.t, post("/api/v1/tenant/enroll-tokens"+q, fmt.Sprintf(`{"username":%q}`, username)), &out)
		wantStatus(h.t, call(h.t, h.ts, http.MethodPost, "/auth/enroll", "",
			fmt.Sprintf(`{"token":%q,"public_key":%q}`, out.Token, k.b64)), http.StatusOK, "enroll")
		return k.of(username)
	}

	h.t.Fatalf("no such kind %q", kind)
	return nil
}

// invited redeems an invitation of the tenant: a new agent with its key.
func (h *homeWorld) invited(bearer, slug string) (string, presented) {
	h.t.Helper()
	resp := registerKey(h.t, h.ts, bearer, "/api/v1/tenant/invitations?tenant="+slug, `{"kind":"agent","caps":["read"],"name_prefix":"inv","uses":1}`)
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("invitation in %s: %d %s", slug, resp.StatusCode, bodyOf(h.t, resp))
	}

	var minted struct {
		Token string `json:"token"`
	}
	decode(h.t, resp, &minted)
	k := newInvitedKey(h.t)
	resp = call(h.t, h.ts, http.MethodPost, "/auth/enroll", "", redeemBody(minted.Token, k, "l", k.proof(minted.Token), ""))
	var enrolled struct {
		Authenticator struct {
			Username string `json:"username"`
		} `json:"authenticator"`
	}
	decode(h.t, resp, &enrolled)
	return enrolled.Authenticator.Username, k.of(enrolled.Authenticator.Username)
}

// present sends the credential and answers the status and the body.
func (h *homeWorld) present(p presented, tenant string) (int, string) {
	h.t.Helper()
	resp := call(h.t, h.ts, http.MethodPost, "/auth/token", "", p(tenant))
	return resp.StatusCode, strings.TrimSpace(bodyOf(h.t, resp))
}

// signsInOnlyTo asserts the whole rule for one credential: home answers
// atHome, and each other tenant answers exactly what a tenant with no seat
// and a tenant that does not exist answer.
func (h *homeWorld) signsInOnlyTo(p presented, home string, atHome int) {
	t := h.t
	t.Helper()
	status, body := h.present(p, home)
	if status != atHome {
		t.Errorf("into %s, where it was made: %d %s, want %d", home, status, body, atHome)
	}

	if status == http.StatusOK {
		var out struct {
			Tenant      string   `json:"tenant"`
			Memberships []string `json:"memberships"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}

		if out.Tenant != home || len(out.Memberships) != 1 || out.Memberships[0] != home {
			t.Errorf("token for %q lists %v, want %s alone", out.Tenant, out.Memberships, home)
		}
	}

	noSeat, noSeatBody := h.present(p, "no-seat-there")
	missing, missingBody := h.present(p, "no-such-tenant")
	if noSeat == http.StatusOK || noSeat != missing || noSeatBody != missingBody {
		t.Fatalf("no seat: %d %s; no such tenant: %d %s; want one refusal", noSeat, noSeatBody, missing, missingBody)
	}

	for _, other := range h.others {
		status, body := h.present(p, other)
		if status != noSeat || body != noSeatBody {
			t.Errorf("into %s: %d %s, want the no-seat answer %d %s", other, status, body, noSeat, noSeatBody)
		}
	}
}

func TestCredentialActsOnlyWhereItWasMade(t *testing.T) {
	eachHomeWorld(t, func(h *homeWorld) {
		h.tenant("no-seat-there", "operator", "")
		for _, homeKind := range []string{"operator", "self-service", "application"} {
			home := h.tenant("home-"+homeKind, homeKind, h.appA)
			chief := h.member("", home, `,"is_admin":true,"password":"x"`)
			admin := keypairToken(h.t, h.ts, "", home, chief, []string{"read", "write", "own", "manage"})

			for _, kind := range []string{"password", "api_key", "public_key", "enrolled key", "invited key"} {
				for _, origin := range []string{"self", "administrator", "operator", "not recorded"} {
					self := origin == "self"
					if self && (kind == "enrolled key" || kind == "invited key") {
						continue // only an administrator mints these
					}

					h.t.Run(strings.Join([]string{homeKind, kind, origin}, "/"), func(t *testing.T) {
						h := h.in(t)
						bearer := map[string]string{"administrator": admin, "not recorded": admin}[origin]
						name, p := "", presented(nil)
						if kind == "invited key" {
							name, p = h.invited(bearer, home)
						} else {
							name = h.member(bearer, home, `,"password":"first"`)
							if self {
								bearer = keypairToken(t, h.ts, "", home, name, nil)
							}

							p = h.makeCredential(kind, bearer, home, name)
						}

						// The later seats do not change where a row with no
						// record signs in.
						if origin == "not recorded" {
							h.w.backend.forgetHome(t, name)
						}

						for _, other := range h.others {
							h.seat(name, other)
						}

						atHome := http.StatusOK
						if homeKind == "application" && (kind == "password" || kind == "api_key") {
							atHome = http.StatusForbidden // application_tenant, as before
						}

						h.signsInOnlyTo(p, home, atHome)
					})
				}
			}
		}
	})
}

// TestUnprovedCredentialSignsInNowhere: a credential with no record of its
// tenant, made while the identity already had two seats. Nothing says which
// tenant made it, so it opens neither, and every tenant gets one answer. The
// password replaces the first one in place, so its row is older than the
// second seat: the age of the row does not give it a home.
func TestUnprovedCredentialSignsInNowhere(t *testing.T) {
	eachHomeWorld(t, func(h *homeWorld) {
		one := h.tenant("two-seats-one", "operator", "")
		two := h.tenant("two-seats-two", "operator", "")
		for _, kind := range []string{"password", "api_key", "public_key"} {
			name := h.member("", one, `,"password":"first"`)
			h.seat(name, two)
			p := h.makeCredential(kind, "", two, name)
			h.w.backend.forgetHome(h.t, name)
			_, want := h.present(p, "no-such-tenant")
			for _, tenant := range []string{one, two, ""} {
				if status, body := h.present(p, tenant); status != http.StatusForbidden || body != want || !strings.Contains(body, `"no_tenant"`) {
					h.t.Errorf("%s into %q: %d %s, want 403 %s", kind, tenant, status, body, want)
				}
			}
		}
	})
}

// TestCredentialsMadeInOneTenantStayThere: one member with a seat in xa and,
// later, a seat in xb. Each credential that was made in xa acts in xa alone,
// and each one that was made in xb acts in xb alone, whoever made it.
func TestCredentialsMadeInOneTenantStayThere(t *testing.T) {
	eachHomeWorld(t, func(h *homeWorld) {
		t, ts := h.t, h.ts
		opCall(t, ts, "POST", "/api/v1/cluster/tenants", `{"slug":"xa","admin":{"username":"alice-xa","password":"a"}}`)
		opCall(t, ts, "POST", "/api/v1/cluster/tenants", `{"slug":"xb","admin":{"username":"bob-xb","password":"b"}}`)
		alice, _ := exchange(t, ts, `{"username":"alice-xa","password":"a"}`, http.StatusOK)
		bob, _ := exchange(t, ts, `{"username":"bob-xb","password":"b"}`, http.StatusOK)

		wantStatus(t, call(t, ts, "POST", "/api/v1/tenant/members", alice, `{"username":"carol-x","password":"set-by-alice"}`), http.StatusOK, "carol in xa")
		password := passwordOf("carol-x", "set-by-alice")
		key := h.makeCredential("api_key", alice, "xa", "carol-x")

		// A key that carol's own session made acts in xa alone too.
		carol, _ := exchange(t, ts, password("xa"), http.StatusOK)
		selfMade := h.makeCredential("api_key", carol, "xa", "")

		wantStatus(t, call(t, ts, "POST", "/api/v1/tenant/members", bob, `{"username":"carol-x","is_admin":true}`), http.StatusOK, "carol in xb")
		wantStatus(t, call(t, ts, "POST", "/api/v1/cluster/namespaces", bob, `{"namespace":"xb-canary","scope":{"k":"v"}}`), http.StatusOK, "namespace in xb")

		for name, p := range map[string]presented{"password": password, "api key": key, "self-made key": selfMade} {
			status, body := h.present(p, "xb")
			if status != http.StatusBadRequest || !strings.Contains(body, `"error":"choose a tenant"`) || !strings.Contains(body, `"memberships":["xa"]`) {
				t.Errorf("%s into xb: %d %s, want 400 with xa alone", name, status, body)
			}

			tok, _ := exchange(t, ts, p("xa"), http.StatusOK)
			if listed := bodyOf(t, call(t, ts, "GET", "/api/v1/cluster/namespaces", tok, "")); strings.Contains(listed, "xb-canary") {
				t.Errorf("%s: the listing in xa shows xb's namespace: %s", name, listed)
			}

			gotCode, gotBody := answerOf(t, ts, "GET", "/auth/ticket?ns=xb-canary", tok, "")
			missCode, missBody := answerOf(t, ts, "GET", "/auth/ticket?ns=no-such-ns", tok, "")
			sameAnswer(t, "GET", "/auth/ticket "+name, missBody, gotBody, missCode, gotCode)
		}

		// A password set in a session in xa stays in xa, and carol's own
		// password set through xb's seat works in xb alone.
		resp := call(t, ts, "POST", "/api/v1/tenant/members/carol-x/password", carol, `{"password":"set-in-xa"}`)
		if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"tenant":"xa"`) {
			t.Errorf("set the password in xa: %d %s", resp.StatusCode, body)
		}

		if status, _ := h.present(passwordOf("carol-x", "set-in-xa"), "xb"); status != http.StatusBadRequest {
			t.Errorf("a password set in xa into xb: %d, want 400", status)
		}

		wantStatus(t, opCall(t, ts, "POST", "/api/v1/tenant/members/carol-x/password?tenant=xb", `{"password":"set-in-xb"}`), http.StatusOK, "the operator sets it in xb")
		if status, _ := h.present(passwordOf("carol-x", "set-in-xb"), "xa"); status != http.StatusBadRequest {
			t.Errorf("a password set in xb into xa: %d, want 400", status)
		}

		exchange(t, ts, passwordOf("carol-x", "set-in-xb")(""), http.StatusOK)
	})
}

// TestCredentialAfterItsSeatIsGone: the identity keeps a seat elsewhere.
// The password answers the one no-seat answer, not the other tenant.
func TestCredentialAfterItsSeatIsGone(t *testing.T) {
	eachHomeWorld(t, func(h *homeWorld) {
		home := h.tenant("left", "operator", "")
		name := h.member("", home, `,"password":"first"`)
		h.seat(name, h.others[0])
		wantStatus(h.t, opCall(h.t, h.ts, "DELETE", "/api/v1/tenant/members/"+name+"?tenant="+home, ""), http.StatusOK, "remove")

		p := passwordOf(name, "first")
		_, want := h.present(p, "no-such-tenant")
		for _, tenant := range []string{"", home, h.others[0]} {
			if status, body := h.present(p, tenant); status != http.StatusForbidden || body != want {
				h.t.Errorf("into %q: %d %s, want 403 %s", tenant, status, body, want)
			}
		}

		h.seat(name, home)
		if status, body := h.present(p, home); status != http.StatusOK {
			h.t.Errorf("after a new seat in the same tenant: %d %s", status, body)
		}
	})
}

// TestVerifyReadsTheHomeOfAnUnstampedKey: the verify route answers as the
// exchange does for a key with no record of its tenant: valid where it was
// made, not valid in a seat that came later.
func TestVerifyReadsTheHomeOfAnUnstampedKey(t *testing.T) {
	eachHomeWorld(t, func(h *homeWorld) {
		t := h.t
		home, later := h.tenant("verify-home", "operator", ""), h.tenant("verify-later", "operator", "")
		name := h.member("", home, `,"kind":"agent"`)
		k := newInvitedKey(t)
		wantStatus(t, opCall(t, h.ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant="+home,
			fmt.Sprintf(`{"username":%q,"kind":"public_key","public_key":%q}`, name, k.b64)), http.StatusOK, "key")
		h.w.backend.forgetHome(t, name)
		h.seat(name, later)

		message := []byte("signed by " + name)
		body := verifyBody(base64.StdEncoding, name, message, ed25519.Sign(k.priv, message))
		for tenant, want := range map[string]bool{home: true, later: false} {
			resp := opCall(t, h.ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant="+tenant, body)
			var out verifyResp
			decode(t, resp, &out)
			if resp.StatusCode != http.StatusOK || out.Valid != want {
				t.Errorf("verify in %s: %d %+v, want valid=%v", tenant, resp.StatusCode, out, want)
			}

			exchanged := map[bool]int{true: http.StatusOK, false: http.StatusBadRequest}[want]
			if status, body := h.present(k.of(name), tenant); status != exchanged {
				t.Errorf("exchange in %s: %d %s, want %d", tenant, status, body, exchanged)
			}
		}
	})
}

// TestEnrolledKeyActsWhereItsTokenWasMade: the member has two seats before
// the token is made, so only the token can say where the key belongs.
func TestEnrolledKeyActsWhereItsTokenWasMade(t *testing.T) {
	eachHomeWorld(t, func(h *homeWorld) {
		first, second := h.tenant("enroll-first", "operator", ""), h.tenant("enroll-second", "operator", "")
		name := h.member("", first, `,"kind":"agent"`)
		h.seat(name, second)
		for made, other := range map[string]string{first: second, second: first} {
			p := h.makeCredential("enrolled key", "", made, name)
			if status, body := h.present(p, made); status != http.StatusOK {
				h.t.Errorf("a key enrolled in %s, there: %d %s, want 200", made, status, body)
			}

			if status, body := h.present(p, other); status != http.StatusBadRequest {
				h.t.Errorf("a key enrolled in %s, into %s: %d %s, want 400", made, other, status, body)
			}
		}
	})
}

// TestActAsNeedsAKeyOfTheClusterTenant: an application acts for others only
// with a key whose home is _cluster. A key with no record of its tenant has
// no home there, so act_as is refused as every other exchange is.
func TestActAsNeedsAKeyOfTheClusterTenant(t *testing.T) {
	eachHomeWorld(t, func(h *homeWorld) {
		t := h.t
		priv, tenant, target := actAsFixture(t, h.ts, "home-actas")
		body := func() string {
			return fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, assertion.Sign(priv, "home-actas", time.Now()), tenant, target)
		}
		exchange(t, h.ts, body(), http.StatusOK)

		h.w.backend.forgetHome(t, "home-actas")
		if _, out := exchange(t, h.ts, body(), http.StatusForbidden); out["code"] != "no_tenant" {
			t.Errorf("act_as with a key that has no home: %v, want the code no_tenant", out)
		}
	})
}

// TestTheClusterTokenGivesAWayBackIn is the last step of the operator's
// procedure (docs/cluster/UPGRADE-CREDENTIAL-HOME.md), over HTTP. The last
// administrator of a tenant and a member of the operator's staff have seats
// in two tenants and passwords with no record, so they sign in nowhere. The
// operator gives each one a way in with X-Cluster-Token and ?tenant= alone,
// and the administrator can then administer.
func TestTheClusterTokenGivesAWayBackIn(t *testing.T) {
	eachHomeWorld(t, func(h *homeWorld) {
		t := h.t
		wantStatus(t, opCall(t, h.ts, http.MethodPost, "/api/v1/cluster/tenants",
			`{"slug":"back-one","admin":{"username":"back-chief","password":"before"}}`), http.StatusOK, "tenant")
		two := h.tenant("back-two", "operator", "")
		staff := h.member("", "back-one", `,"password":"before"`)
		h.seat("back-chief", two)
		h.seat(staff, "_cluster")
		for _, name := range []string{"back-chief", staff} {
			h.w.backend.forgetHome(t, name)
			for _, tenant := range []string{"", "back-one", two, "_cluster"} {
				if status, body := h.present(passwordOf(name, "before"), tenant); status != http.StatusForbidden || !strings.Contains(body, `"no_tenant"`) {
					t.Fatalf("%s into %q before: %d %s, want 403 no_tenant", name, tenant, status, body)
				}
			}
		}

		// 1. A new password for the administrator, in their tenant.
		wantStatus(t, opCall(t, h.ts, http.MethodPost, "/api/v1/tenant/members/back-chief/password?tenant=back-one",
			`{"password":"after"}`), http.StatusOK, "the administrator's new password")
		chief, out := exchange(t, h.ts, `{"username":"back-chief","password":"after"}`, http.StatusOK)
		claims, _ := out["claims"].(map[string]any)
		if out["tenant"] != "back-one" || claims["is_admin"] != true {
			t.Fatalf("the administrator's session: %v", out)
		}

		wantStatus(t, call(t, h.ts, http.MethodPost, "/api/v1/tenant/members", chief, `{"username":"back-new","password":"n"}`), http.StatusOK, "administer")
		if status, _ := h.present(passwordOf("back-chief", "before"), "back-one"); status != http.StatusUnauthorized {
			t.Errorf("the old password: %d, want 401", status)
		}

		// 2. A key for the second tenant. The password stays in the first.
		key := h.makeCredential("api_key", "", two, "back-chief")
		for _, c := range []struct {
			p      presented
			tenant string
			want   int
		}{
			{key, two, http.StatusOK}, {key, "back-one", http.StatusBadRequest},
			{passwordOf("back-chief", "after"), "back-one", http.StatusOK}, {passwordOf("back-chief", "after"), two, http.StatusBadRequest},
		} {
			if status, body := h.present(c.p, c.tenant); status != c.want {
				t.Errorf("into %s: %d %s, want %d", c.tenant, status, body, c.want)
			}
		}

		// 3. Staff: a password for _cluster, and a one-time enrollment for
		// a key in the tenant.
		wantStatus(t, opCall(t, h.ts, http.MethodPost, "/api/v1/tenant/members/"+staff+"/password?tenant=_cluster",
			`{"password":"after"}`), http.StatusOK, "the staff password")
		if status, body := h.present(passwordOf(staff, "after"), "_cluster"); status != http.StatusOK {
			t.Errorf("staff into _cluster: %d %s", status, body)
		}

		enrolled := h.makeCredential("enrolled key", "", "back-one", staff)
		if status, body := h.present(enrolled, "back-one"); status != http.StatusOK {
			t.Errorf("staff into the tenant with the key: %d %s", status, body)
		}

		if status, _ := h.present(enrolled, "_cluster"); status != http.StatusBadRequest {
			t.Errorf("the tenant's key into _cluster: %d, want 400", status)
		}
	})
}

// TestAPasswordForAnExistingIdentityIsRefused: a request that seats an
// identity that exists never sets its password, so a password in it is
// refused and nothing changes. The answer is one text wherever the identity
// has seats, and it says no more than create_only says to the same caller.
func TestAPasswordForAnExistingIdentityIsRefused(t *testing.T) {
	eachHomeWorld(t, func(h *homeWorld) {
		t := h.t
		mine, theirs := h.tenant("exist-mine", "operator", ""), h.tenant("exist-theirs", "operator", "")
		boss := keypairToken(t, h.ts, "", mine, h.member("", mine, `,"is_admin":true,"password":"x"`), []string{"read", "write", "own", "manage"})
		here := h.member("", mine, `,"password":"first"`)
		there := h.member("", theirs, `,"is_admin":true,"password":"first"`)
		nowhere := h.member("", theirs, `,"password":"first"`)
		wantStatus(t, opCall(t, h.ts, http.MethodDelete, "/api/v1/tenant/members/"+nowhere+"?tenant="+theirs, ""), http.StatusOK, "unseat")

		refused := func(what string, resp *http.Response) string {
			t.Helper()
			body := bodyOf(t, resp)
			if resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"code":"existing_identity_password"`) {
				t.Errorf("%s: %d %s, want 409 existing_identity_password", what, resp.StatusCode, body)
			}

			return body
		}
		answers := map[string]bool{}
		for _, name := range []string{here, there, nowhere} {
			answers[refused("seat "+name, call(t, h.ts, http.MethodPost, "/api/v1/tenant/members", boss,
				fmt.Sprintf(`{"username":%q,"password":"second"}`, name)))] = true
			answers[refused("operator seats "+name, opCall(t, h.ts, http.MethodPost, "/api/v1/tenant/members?tenant="+mine,
				fmt.Sprintf(`{"username":%q,"password":"second"}`, name)))] = true
			answers[refused("a tenant for "+name, opCall(t, h.ts, http.MethodPost, "/api/v1/cluster/tenants",
				fmt.Sprintf(`{"slug":"exist-new","admin":{"username":%q,"password":"second"}}`, name)))] = true
			if status, _ := h.present(passwordOf(name, "second"), ""); status != http.StatusUnauthorized {
				t.Errorf("the refused password of %s: %d, want 401", name, status)
			}
		}

		if len(answers) != 1 {
			t.Errorf("%d different answers, want one: %v", len(answers), answers)
		}

		// Nothing was changed: no seat, no tenant, and the password works.
		ctx, store := context.Background(), h.w.backend.store()
		id, _, _ := store.IdentityByUsername(ctx, there)
		if seats, err := store.MembershipsOf(ctx, id.ID); err != nil || len(seats) != 1 {
			t.Errorf("%d seats after the refusals (%v), want 1", len(seats), err)
		}

		if _, found, err := store.TenantBySlug(ctx, "exist-new"); found || err != nil {
			t.Errorf("the refused tenant exists: %v %v", found, err)
		}

		if status, body := h.present(passwordOf(there, "first"), theirs); status != http.StatusOK {
			t.Errorf("the password after the refusals: %d %s", status, body)
		}

		// A different kind is refused as before, with or without a password.
		agent := h.member("", theirs, `,"kind":"agent"`)
		for _, password := range []string{"", "second"} {
			resp := call(t, h.ts, http.MethodPost, "/api/v1/tenant/members", boss, fmt.Sprintf(`{"username":%q,"password":%q}`, agent, password))
			if body := bodyOf(t, resp); resp.StatusCode != http.StatusConflict || !strings.Contains(body, "different kind") {
				t.Errorf("an agent named as a person: %d %s", resp.StatusCode, body)
			}
		}

		// Without a password the same requests work, and the password that
		// the person has stays where it was.
		wantStatus(t, call(t, h.ts, http.MethodPost, "/api/v1/tenant/members", boss, fmt.Sprintf(`{"username":%q}`, there)), http.StatusOK, "seat with no password")
		wantStatus(t, opCall(t, h.ts, http.MethodPost, "/api/v1/cluster/tenants",
			fmt.Sprintf(`{"slug":"exist-new","admin":{"username":%q}}`, there)), http.StatusOK, "a tenant with no password")
		if _, out := exchange(t, h.ts, passwordOf(there, "first")(""), http.StatusOK); out["tenant"] != theirs {
			t.Errorf("the password signs in to %v, want %s", out["tenant"], theirs)
		}
	})
}

// TestAnApplicationNamesNoForeignIdentity: an application that may not name
// an identity gets that refusal, 403, before the password is looked at.
func TestAnApplicationNamesNoForeignIdentity(t *testing.T) {
	ts, _, _ := identityHarness(t)
	_, tenant, target := actAsFixture(t, ts, "own-app")
	priv, _ := seatApplication(t, ts, "own-app-two", []string{"tenant.create", "member.create"})
	_, other, _ := exchangeApplication(t, ts, "own-app-two", priv, http.StatusOK)
	wantStatus(t, call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", other,
		fmt.Sprintf(`{"slug":"own-other","admin":{"username":%q,"password":"p"}}`, target)), http.StatusForbidden, "a foreign first administrator")
	wantStatus(t, opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant="+tenant,
		fmt.Sprintf(`{"username":%q,"password":"p"}`, target)), http.StatusConflict, "the operator names it with a password")
}
