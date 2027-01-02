package api_test

// TestOtherOrganizationEveryRoute is the generated cross-organization
// test named in docs/cluster/PERMISSIONS.md. A route with no case fails.
// An admin, a member, an application, an act_as token, a sponsored seat,
// a person with a seat in both organizations, a caller with no bearer
// and a token from before a demotion each call every route with the
// other organization's ids and names.
// A 200 or a 204 names none of that organization's display names,
// membership ids or secrets, and its rows stay the same. Where the
// admin's answer is not a missing credential or the admin's own rows,
// it is 401, 403 or 404, and on those routes no other caller gets a
// 200 or a 204. A revoke of an enrollment token the caller
// does not hold answers 204, and that token still enrolls.

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/assertion"
)

const (
	xoHomeSlug    = "xo-home"
	xoHomeName    = "XoHomeDisplay"
	xoAwaySlug    = "xo-away"
	xoAwayName    = "XoAwayDisplay"
	xoAlice       = "xo-alice"
	xoMallory     = "xo-mallory"
	xoNS          = "xo-orders"
	xoNSName      = "XoOrdersDisplay"
	xoTeam        = "xo-team"
	xoAwayPass    = "away-secret-phrase"
	xoHomePass    = "home-secret-phrase"
	xoHidden      = "xo-hidden@away.test"
	xoBob         = "xo-bob"
	xoBobPass     = "bob-secret-phrase"
	xoSecond      = "xo-second"
	xoSecondPass  = "second-secret-phrase"
	xoDual        = "xo-dual"
	xoDualPass    = "dual-secret-phrase"
	xoScout       = "xo-scout"
	xoHomeNS      = "xo-home-ns"
	xoHomeTeam    = "xo-home-team"
	xoTrash       = "xo-trash"
	xoTrashName   = "XoTrashDisplay"
	xoScoped      = "xo-scoped"
	xoScopedName  = "XoScopedDisplay"
	xoForeign     = "xo-app-foreign"
	xoForeignName = "XoAppForeign"
	xoConsole     = "xo-console-token-0123456789abcdef"
	xoMissing     = "xo-missing"
)

// xoCase is one route. home: the caller's own list or settings. open: a
// public route, which names no organization. bound: a create the
// credential keeps in the caller's organization. quiet: 204 and an empty
// body, the same answer as an object the caller does not hold. Every
// other case must refuse.
type xoCase struct {
	home  bool
	open  bool
	bound bool
	quiet bool
	body  string
	query string
	id    string
}

var xoCases = map[string]xoCase{
	"GET /health":                                                           {open: true},
	"GET /readyz":                                                           {open: true},
	"GET /api/v1/version":                                                   {open: true},
	"GET /auth/ticket/pubkey":                                               {open: true},
	"GET /auth/providers":                                                   {open: true},
	"POST /auth/login":                                                      {body: `{"username":"xo-mallory","password":"not-the-secret"}`},
	"POST /auth/token":                                                      {body: `{"username":"xo-mallory","password":"not-the-secret"}`},
	"POST /auth/enroll":                                                     {body: "@enroll"},
	"POST /auth/introspect":                                                 {body: `{"token":"not-a-real-token"}`},
	"POST /auth/oidc/code":                                                  {body: `{"issuer":"https://idp.example","client_id":"c","code":"nope","code_verifier":"nope","redirect_uri":"https://app.example/cb"}`},
	"POST /api/v1/cluster/register":                                         {body: `{"id":"xo-node"}`},
	"POST /api/v1/cluster/heartbeat":                                        {body: `{"id":"xo-node"}`},
	"POST /api/v1/cluster/telemetry":                                        {body: `{"id":"xo-node"}`},
	"GET /api/v1/cluster/info":                                              {},
	"GET /api/v1/cluster/nodes":                                             {},
	"GET /api/v1/cluster/stats":                                             {},
	"GET /api/v1/cluster/metrics":                                           {},
	"GET /api/v1/cluster/telemetry/history":                                 {},
	"GET /api/v1/cluster/events":                                            {},
	"GET /api/v1/cluster/route/{id}":                                        {},
	"GET /api/v1/query/endpoint":                                            {},
	"GET /api/v1/cluster/tenants":                                           {},
	"POST /api/v1/cluster/tenants":                                          {body: `{"slug":"xo-away","admin":{"username":"xo-mallory","password":"not-the-secret"}}`},
	"DELETE /api/v1/cluster/tenants/{slug}":                                 {},
	"PUT /api/v1/cluster/tenants/{slug}/settings":                           {body: `{"namespace_retention_days":30}`},
	"GET /api/v1/tenant/settings":                                           {home: true},
	"PATCH /api/v1/cluster/tenants/{slug}":                                  {body: `{"display_name":"Renamed"}`},
	"GET /api/v1/cluster/applications/origins":                              {},
	"PUT /api/v1/cluster/applications/origins":                              {body: `{"origins":[]}`},
	"GET /api/v1/tenant/members":                                            {home: true},
	"POST /api/v1/tenant/members":                                           {bound: true, body: `{"username":"xo-stranger","password":"not-the-secret"}`},
	"PATCH /api/v1/tenant/members/{name}":                                   {body: `{"is_admin":false}`},
	"DELETE /api/v1/tenant/members/{name}":                                  {},
	"POST /api/v1/tenant/members/{name}/password":                           {body: `{"password":"not-the-secret"}`},
	"GET /api/v1/tenant/authenticators":                                     {home: true},
	"POST /api/v1/tenant/authenticators":                                    {body: `{"username":"xo-mallory","kind":"api_key"}`},
	"DELETE /api/v1/tenant/authenticators/{id}":                             {query: "?username=xo-mallory&tenant=xo-away"},
	"POST /api/v1/tenant/authenticators/verify":                             {body: "@verify"},
	"POST /api/v1/tenant/enroll-tokens":                                     {body: `{"username":"xo-mallory","caps":["read"]}`},
	"POST /api/v1/tenant/enroll-tokens/revoke":                              {quiet: true, body: "@revoke"},
	"GET /api/v1/tenant/invitations":                                        {home: true},
	"POST /api/v1/tenant/invitations":                                       {bound: true, body: `{"kind":"agent","caps":["read"]}`},
	"DELETE /api/v1/tenant/invitations/{id}":                                {},
	"GET /api/v1/account":                                                   {},
	"POST /api/v1/account":                                                  {body: `{"id_token":"not-a-real-token"}`},
	"POST /api/v1/account/tenants":                                          {body: `{"slug":"xo-away"}`},
	"DELETE /api/v1/account/tenants/{slug}":                                 {},
	"POST /api/v1/account/invitations/redeem":                               {body: `{"token":"in_not-the-secret"}`},
	"GET /api/v1/tenant/person-invitations":                                 {home: true},
	"POST /api/v1/tenant/person-invitations":                                {bound: true, body: `{"email":"xo-stranger@home.example"}`},
	"DELETE /api/v1/tenant/person-invitations/{id}":                         {},
	"GET /api/v1/tenant/graph":                                              {home: true},
	"GET /api/v1/tenant/teams":                                              {home: true},
	"POST /api/v1/tenant/teams":                                             {bound: true, body: `{"name":"xo-local"}`},
	"PATCH /api/v1/tenant/teams/{name}":                                     {body: `{"name":"xo-renamed"}`},
	"DELETE /api/v1/tenant/teams/{name}":                                    {},
	"PUT /api/v1/tenant/teams/{name}/members/{username}":                    {},
	"DELETE /api/v1/tenant/teams/{name}/members/{username}":                 {},
	"PUT /api/v1/tenant/teams/{name}/grants":                                {body: `{"namespace":"xo-orders","access":"read"}`},
	"DELETE /api/v1/tenant/teams/{name}/grants":                             {query: "?namespace=xo-orders&tenant=xo-away"},
	"GET /api/v1/tenant/sessions":                                           {home: true},
	"GET /api/v1/tenant/access/seat":                                        {query: "?username=xo-mallory&tenant=xo-away"},
	"GET /api/v1/tenant/access/namespace":                                   {query: "?namespace=xo-orders&tenant=xo-away"},
	"GET /api/v1/tenant/grants":                                             {home: true, query: "?namespace=xo-orders&username=xo-mallory&tenant=xo-away"},
	"POST /api/v1/tenant/grants":                                            {body: `{"username":"xo-mallory","namespace":"xo-orders","access":"read"}`},
	"DELETE /api/v1/tenant/grants":                                          {query: "?username=xo-mallory&namespace=xo-orders&tenant=xo-away"},
	"POST /api/v1/tenant/namespaces":                                        {body: `{"namespace":"xo-orders"}`},
	"GET /api/v1/tenant/namespaces":                                         {},
	"PATCH /api/v1/tenant/namespaces/{ns}":                                  {body: `{"display_name":"Renamed"}`},
	"DELETE /api/v1/tenant/namespaces/{ns}":                                 {},
	"POST /api/v1/tenant/namespaces/{ns}/restore":                           {},
	"GET /auth/ticket":                                                      {query: "?ns=xo-orders&verbs=read&tenant=xo-away"},
	"POST /api/v1/cluster/resolve/{id}":                                     {},
	"POST /api/v1/cluster/namespaces":                                       {body: `{"namespace":"xo-orders"}`},
	"GET /api/v1/cluster/namespaces":                                        {home: true},
	"GET /api/v1/cluster/namespaces/{ns}":                                   {},
	"PATCH /api/v1/cluster/namespaces/{ns}":                                 {body: `{"scope":{"firm":"x"}}`},
	"DELETE /api/v1/cluster/namespaces/{ns}":                                {},
	"POST /api/v1/cluster/namespaces/{ns}/cordon":                           {},
	"POST /api/v1/cluster/namespaces/{ns}/uncordon":                         {},
	"POST /api/v1/cluster/namespaces/{ns}/restore":                          {},
	"POST /api/v1/cluster/namespaces/{ns}/purge":                            {},
	"POST /api/v1/cluster/namespaces/{ns}/durability":                       {body: `{"mode":"sync"}`},
	"PUT /api/v1/cluster/namespaces/{ns}/allowed-kinds":                     {body: `{"everyone":[],"by_grant":[]}`},
	"DELETE /api/v1/cluster/namespaces/{ns}/allowed-kinds":                  {},
	"PATCH /api/v1/cluster/namespaces/{ns}/indexes":                         {body: `{"indexes":[{"name":"xo-index","type":"btree","column":"seq"}]}`},
	"GET /api/v1/cluster/namespaces/{ns}/indexes":                           {},
	"POST /api/v1/cluster/namespaces/{ns}/indexes":                          {body: `{"name":"xo-index","type":"btree","column":"seq"}`},
	"DELETE /api/v1/cluster/namespaces/{ns}/indexes/{name}":                 {},
	"POST /api/v1/cluster/namespaces/{ns}/indexes/{name}/rebuild":           {},
	"GET /api/v1/cluster/namespaces/{ns}/columns":                           {},
	"POST /api/v1/cluster/namespaces/move":                                  {body: `{"namespace":"xo-orders","tenant":"xo-home"}`},
	"POST /api/v1/cluster/namespaces/move/{id}/reverse":                     {},
	"GET /api/v1/cluster/namespaces/moves":                                  {},
	"POST /api/v1/cluster/namespaces/{ns}/transfers":                        {body: `{"group":"xo-group"}`},
	"GET /api/v1/cluster/namespaces/{ns}/transfers":                         {},
	"GET /api/v1/cluster/transfers/{id}":                                    {},
	"POST /api/v1/cluster/transfers/{id}/cancel":                            {},
	"GET /api/v1/cluster/groups/{id}/instances":                             {},
	"GET /api/v1/cluster/groups/{id}/namespaces":                            {},
	"GET /api/v1/cluster/groups/{id}/settings":                              {},
	"GET /api/v1/cluster/groups/{id}/terms":                                 {},
	"GET /api/v1/cluster/groups/{id}/terms/{term}":                          {},
	"POST /api/v1/cluster/groups/{id}/promote":                              {body: `{}`},
	"DELETE /api/v1/cluster/groups/{id}/instances/{iid}":                    {},
	"DELETE /api/v1/cluster/groups/{id}/members/{instance}/pending-deletes": {},
	"POST /api/v1/cluster/instances/register":                               {body: `{"id":"xo-instance"}`},
	"POST /api/v1/cluster/instances/{id}/heartbeat":                         {body: `{}`},
	"GET /api/v1/cluster/nodes/{id}":                                        {},
	"POST /api/v1/cluster/nodes/{id}/cordon":                                {},
	"POST /api/v1/cluster/nodes/{id}/uncordon":                              {},
	"DELETE /api/v1/cluster/nodes/{id}":                                     {},
	"POST /api/v1/cluster/state/{id}/repin":                                 {},
}

type xoIDs struct {
	authID     string
	homeAuthID string
	invID      string
	personID   string
	enrollBody string
	verifyBody string
	revokeBody string
}

func TestOtherOrganizationEveryRoute(t *testing.T) {
	routes := registeredRoutes(t)
	seen := map[string]bool{}
	for _, r := range routes {
		seen[r] = true
		if _, ok := xoCases[r]; !ok {
			t.Errorf("route %q has no cross-organization case", r)
		}
	}

	for r := range xoCases {
		if !seen[r] {
			t.Errorf("xoCases names %q, which Handler() does not register", r)
		}
	}

	if t.Failed() {
		t.FailNow()
	}

	ts, ids, _, _ := identityHarnessWithConsole(t, xoConsole)
	away := xoMake(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"`+xoAwaySlug+`","display_name":"`+xoAwayName+`","admin":{"username":"`+xoMallory+`","password":"`+xoAwayPass+`"}}`), "away")
	xoMake(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"`+xoHomeSlug+`","display_name":"`+xoHomeName+`","admin":{"username":"`+xoAlice+`","password":"`+xoHomePass+`"}}`), "home")
	xoMake(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant="+xoAwaySlug,
		`{"namespace":"`+xoNS+`","display_name":"`+xoNSName+`"}`), "namespace")
	xoMake(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant="+xoHomeSlug,
		`{"namespace":"`+xoHomeNS+`","display_name":"XoHomeNs"}`), "home namespace")
	xoMake(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant="+xoAwaySlug,
		`{"namespace":"`+xoTrash+`","display_name":"`+xoTrashName+`"}`), "trash namespace")
	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/"+xoTrash, ""); resp.StatusCode/100 != 2 {
		t.Fatalf("trash %s: %d %s", xoTrash, resp.StatusCode, xoRead(t, resp))
	}

	mallory, _ := exchange(t, ts, `{"username":"`+xoMallory+`","password":"`+xoAwayPass+`"}`, http.StatusOK)
	xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", mallory, `{"name":"`+xoTeam+`"}`), "team")
	second := xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/members", mallory,
		`{"username":"`+xoSecond+`","password":"`+xoSecondPass+`"}`), "second member")
	xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", mallory,
		`{"username":"`+xoSecond+`","namespace":"`+xoNS+`","access":"read"}`), "grant")
	issued := xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", mallory,
		`{"username":"`+xoMallory+`","kind":"api_key","label":"etl"}`), "api key")
	inv := xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/invitations", mallory,
		`{"kind":"agent","caps":["read"]}`), "invitation")
	person := xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/person-invitations", mallory,
		`{"email":"`+xoHidden+`"}`), "person invitation")
	enrolled := xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", mallory,
		`{"username":"`+xoMallory+`","caps":["read"]}`), "enrollment token")

	alice, _ := exchange(t, ts, `{"username":"`+xoAlice+`","password":"`+xoHomePass+`"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice,
		`{"username":"xo-demoted","password":"xo-demoted-pw","is_admin":true}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat xo-demoted: %d %s", resp.StatusCode, xoRead(t, resp))
	}

	demoted, _ := exchange(t, ts, `{"username":"xo-demoted","password":"xo-demoted-pw"}`, http.StatusOK)
	if _, err := ids.SetMembershipAdmin(context.Background(), ids.tenants[xoHomeSlug].ID, "xo-demoted", false); err != nil {
		t.Fatal(err)
	}
	xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"`+xoHomeTeam+`"}`), "home team")
	homeKey := xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", alice,
		`{"username":"`+xoAlice+`","kind":"api_key","label":"home"}`), "home api key")
	bob := xoMember(t, ts, alice, xoBob, xoBobPass)
	dual := xoDualSeat(t, ts, alice)
	appTok, appMember := xoApplication(t, ts)
	actTok := xoActAs(t, ts)
	scout := xoSponsored(t, ts, alice)
	clusterTok := xoClusterSeat(t, ts)

	awayID := xoStr(away, "tenant", "id")
	xoPlant(ids, awayID, appMember)

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	msg := base64.StdEncoding.EncodeToString([]byte("ping"))
	sig := base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
	revoke := xoStr(enrolled, "token")
	if revoke == "" {
		t.Fatal("enrollment token")
	}

	fix := xoIDs{
		authID:     xoStr(issued, "authenticator", "id"),
		invID:      xoStr(inv, "invitation", "id"),
		personID:   xoStr(person, "invitation", "id"),
		homeAuthID: xoStr(homeKey, "authenticator", "id"),
		enrollBody: `{"token":"en_not-the-secret","public_key":"` + base64.StdEncoding.EncodeToString(pub) + `","alg":"ed25519","label":"laptop"}`,
		verifyBody: `{"username":"` + xoMallory + `","message":"` + msg + `","signature":"` + sig + `"}`,
		revokeBody: `{"token":"` + revoke + `"}`,
	}
	if fix.authID == "" || fix.homeAuthID == "" || fix.invID == "" || fix.personID == "" {
		t.Fatalf("ids auth=%q home=%q inv=%q person=%q", fix.authID, fix.homeAuthID, fix.invID, fix.personID)
	}

	canaries := []string{
		xoAwayName, xoNSName, xoTrashName, xoScopedName, xoForeignName,
		xoAwayPass, xoSecondPass, xoHidden,
		awayID,
		xoStr(away, "admin", "id"),
		xoStr(second, "member", "id"),
		xoStr(issued, "key"),
		xoStr(inv, "token"),
		revoke,
	}
	for _, s := range canaries {
		if s == "" {
			t.Fatal("a canary is empty")
		}
	}

	before := xoAwayRows(ids, awayID)
	adminRefused := map[string]bool{}
	callers := []struct{ name, tok string }{
		{"admin", alice},
		{"member", bob},
		{"application", appTok},
		{"act_as", actTok},
		{"sponsored", scout},
		{"both", dual},
		{"nobody", ""},
		{"demoted", demoted},
	}
	for _, caller := range callers {
		for _, pattern := range routes {
			t.Run(caller.name+" "+pattern, func(t *testing.T) {
				c := xoCases[pattern]
				method, path, body := c.request(pattern, fix)
				resp := call(t, ts, method, path, caller.tok, body)
				raw := xoRead(t, resp)
				text := raw + "\n" + xoHeaderText(resp.Header)
				if secret := xoHit(text, canaries); secret != "" {
					t.Errorf("the answer names %q\n%d %s", secret, resp.StatusCode, xoClip(raw))
				}

				if resp.StatusCode >= 500 {
					t.Errorf("status %d\n%s", resp.StatusCode, xoClip(raw))
				}

				if caller.name == "admin" {
					switch {
					case c.open:
					case c.home, c.bound:
						if resp.StatusCode/100 != 2 {
							t.Errorf("the caller's own route answered %d\n%s", resp.StatusCode, xoClip(raw))
						}

						own := []string{xoAwaySlug, xoSecond, xoTrash}
						if c.home {
							own = append(own, xoMallory, xoNS, xoTeam)
						}

						if secret := xoHit(raw, own); secret != "" {
							t.Errorf("the caller's own answer names %q\n%s", secret, xoClip(raw))
						}
					case c.quiet:
						if resp.StatusCode != http.StatusNoContent || strings.TrimSpace(raw) != "" {
							t.Errorf("status %d, want 204 and an empty body\n%s", resp.StatusCode, xoClip(raw))
						}
					default:
						if !xoNonTenant(raw) {
							switch resp.StatusCode {
							case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
							default:
								t.Errorf("status %d, want a refusal\n%s", resp.StatusCode, xoClip(raw))
							}
						}
					}

					if !xoNonTenant(raw) && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound) {
						adminRefused[pattern] = true
					}

					return
				}

				if adminRefused[pattern] && resp.StatusCode/100 == 2 {
					t.Errorf("status %d on a route the admin is refused\n%s", resp.StatusCode, xoClip(raw))
				}
			})
		}
	}

	xoTwoNames(t, ts, alice, fix, canaries)
	xoProbes(t, ts, alice, appTok, ids, canaries)

	if got := xoAwayRows(ids, awayID); got != before {
		t.Errorf("the other organization changed\nbefore %s\nafter  %s", xoClip(before), xoClip(got))
	}

	pub2, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	resp := call(t, ts, http.MethodPost, "/auth/enroll", "",
		`{"token":"`+revoke+`","public_key":"`+base64.StdEncoding.EncodeToString(pub2)+`","alg":"ed25519","label":"still"}`)
	if resp.StatusCode/100 != 2 {
		t.Errorf("the enrollment token no longer works: %d %s", resp.StatusCode, xoClip(xoRead(t, resp)))
	}

	for _, pattern := range routes {
		t.Run("right "+pattern, func(t *testing.T) {
			xoProveRight(t, ts, pattern, xoCases[pattern], fix, alice)
		})
	}

	t.Run("cluster seat", func(t *testing.T) {
		resp := call(t, ts, http.MethodGet, "/api/v1/tenant/members?tenant="+xoAwaySlug, clusterTok, "")
		raw := xoRead(t, resp)
		if secret := xoHit(raw+"\n"+xoHeaderText(resp.Header), []string{xoAwayPass, xoSecondPass, xoHidden, xoStr(issued, "key"), revoke}); secret != "" {
			t.Errorf("the cluster seat's answer names %q\n%d %s", secret, resp.StatusCode, xoClip(raw))
		}

		if resp.StatusCode >= 500 {
			t.Errorf("status %d\n%s", resp.StatusCode, xoClip(raw))
		}

		if adminRefused["GET /api/v1/tenant/members"] && resp.StatusCode/100 == 2 {
			t.Errorf("status %d on a route the admin is refused\n%s", resp.StatusCode, xoClip(raw))
		}
	})
}

func (c xoCase) request(pattern string, f xoIDs) (method, path, body string) {
	method, path, _ = strings.Cut(pattern, " ")
	id := c.id
	if id == "" {
		id = xoPathID(pattern, f)
	}

	name := xoPathName(pattern)
	path = strings.NewReplacer(
		"{slug}", xoAwaySlug,
		"{ns}", xoNS,
		"{name}", name,
		"{username}", xoMallory,
		"{id}", id,
		"{iid}", "xo-instance",
		"{instance}", "xo-instance",
		"{term}", "7",
	).Replace(path)
	q := c.query
	if q == "" {
		q = "?tenant=" + xoAwaySlug
	}

	body = c.body
	switch body {
	case "@enroll":
		body = f.enrollBody
	case "@verify":
		body = f.verifyBody
	case "@revoke":
		body = f.revokeBody
	}

	return method, path + q, body
}

func xoPathID(pattern string, f xoIDs) string {
	switch {
	case strings.Contains(pattern, "/authenticators/{id}"):
		return f.authID
	case strings.Contains(pattern, "/person-invitations/{id}"):
		return f.personID
	case strings.Contains(pattern, "/invitations/{id}"):
		return f.invID
	case strings.Contains(pattern, "/route/{id}"), strings.Contains(pattern, "/resolve/{id}"), strings.Contains(pattern, "/state/{id}"):
		return xoNS
	case strings.Contains(pattern, "/transfers/{id}"), strings.Contains(pattern, "/move/{id}"):
		return "xo-transfer"
	case strings.Contains(pattern, "/nodes/{id}"):
		return "xo-node"
	case strings.Contains(pattern, "/instances/{id}"):
		return "xo-instance"
	case strings.Contains(pattern, "/groups/{id}"):
		return "xo-group"
	default:
		return "xo-object"
	}
}

func xoPathName(pattern string) string {
	switch {
	case strings.Contains(pattern, "/indexes/"):
		return "xo-index"
	case strings.Contains(pattern, "/teams/"):
		return xoTeam
	default:
		return xoMallory
	}
}

func xoMake(t *testing.T, resp *http.Response, what string) map[string]any {
	t.Helper()
	raw := xoRead(t, resp)
	if resp.StatusCode/100 != 2 {
		t.Fatalf("%s: %d %s", what, resp.StatusCode, raw)
	}

	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("%s: %s", what, raw)
	}

	return m
}

func xoStr(m map[string]any, keys ...string) string {
	var cur any = m
	for _, k := range keys {
		obj, _ := cur.(map[string]any)
		if obj == nil {
			return ""
		}

		cur = obj[k]
	}

	s, _ := cur.(string)
	return s
}

func xoRead(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

func xoHit(body string, secrets []string) string {
	for _, s := range secrets {
		if s != "" && xoHas(body, s) {
			return s
		}
	}

	return ""
}

// xoHas reports s as its own token. A short id such as i-3 is not a hit
// inside a longer id such as i-31.
func xoHas(body, s string) bool {
	for i := 0; i+len(s) <= len(body); {
		j := strings.Index(body[i:], s)
		if j < 0 {
			return false
		}

		j += i
		before := j == 0 || !xoIDChar(body[j-1])
		after := j+len(s) == len(body) || !xoIDChar(body[j+len(s)])
		if before && after {
			return true
		}

		i = j + 1
	}

	return false
}

func xoIDChar(b byte) bool {
	return b == '-' || b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

func xoClip(s string) string {
	if len(s) > 400 {
		return s[:400]
	}

	return s
}

// xoNonTenant is a refusal that stops before the organization is the
// reason: the operator credential, the console credential, the cluster
// credential, a missing bearer, or a capability the route asks for.
func xoNonTenant(body string) bool {
	for _, s := range []string{
		"operator credential required",
		"authentication required",
		"invalid cluster token",
		"acting token or cluster credential required",
		"cluster token or bearer required",
		"this route takes the cluster credential only",
		"tenant admin required",
		"this credential lacks",
		"console_only",
		"namespace move is not enabled",
		"this route is for applications",
		"this route is for tenants",
		"an application must name",
		"operator console only",
	} {
		if strings.Contains(body, s) {
			return true
		}
	}

	return false
}

func xoHeaderText(h http.Header) string {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}

	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		for _, v := range h[k] {
			b.WriteString(k)
			b.WriteString(": ")
			b.WriteString(v)
			b.WriteByte('\n')
		}
	}

	return b.String()
}

func xoMember(t *testing.T, ts *httptest.Server, admin, name, password string) string {
	t.Helper()
	xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin,
		`{"username":"`+name+`","password":"`+password+`"}`), name)
	tok, _ := exchange(t, ts, `{"username":"`+name+`","password":"`+password+`","tenant":"`+xoHomeSlug+`"}`, http.StatusOK)
	return tok
}

func xoDualSeat(t *testing.T, ts *httptest.Server, alice string) string {
	t.Helper()
	xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice,
		`{"username":"`+xoDual+`","password":"`+xoDualPass+`"}`), "dual home")
	resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant="+xoAwaySlug,
		`{"username":"`+xoDual+`"}`)
	if resp.StatusCode/100 != 2 {
		t.Fatalf("dual away seat: %d %s", resp.StatusCode, xoRead(t, resp))
	}

	tok, _ := exchange(t, ts, `{"username":"`+xoDual+`","password":"`+xoDualPass+`","tenant":"`+xoHomeSlug+`"}`, http.StatusOK)
	return tok
}

func xoApplication(t *testing.T, ts *httptest.Server) (string, string) {
	t.Helper()
	priv, member := seatApplication(t, ts, "xo-app", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, "xo-app", priv, http.StatusOK)
	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"xo-app-t","display_name":"XoApp","admin":{"username":"xo-app-admin","password":""}}`)
	if resp.StatusCode/100 != 2 {
		t.Fatalf("application tenant: %d %s", resp.StatusCode, xoRead(t, resp))
	}

	return tok, member
}

func xoActAs(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	priv, _ := seatApplication(t, ts, "xo-act", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	if resp := opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/xo-act?tenant=_cluster", `{"act_as":true}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("act_as grant: %d %s", resp.StatusCode, xoRead(t, resp))
	}

	_, tok, _ := exchangeApplication(t, ts, "xo-act", priv, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"xo-act-t","display_name":"XoAct","admin":{"username":"xo-act-admin","password":""}}`); resp.StatusCode/100 != 2 {
		t.Fatalf("act_as tenant: %d %s", resp.StatusCode, xoRead(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=xo-act-t", tok,
		`{"username":"xo-act-target","kind":"person","password":""}`); resp.StatusCode/100 != 2 {
		t.Fatalf("act_as target: %d %s", resp.StatusCode, xoRead(t, resp))
	}

	signed := assertion.Sign(priv, "xo-act", time.Now())
	acting, _ := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":"xo-act-t","act_as":"xo-act-admin","admin":true}`, signed), http.StatusOK)
	return acting
}

func xoSponsored(t *testing.T, ts *httptest.Server, alice string) string {
	t.Helper()
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice,
		`{"username":"`+xoScout+`","kind":"agent","sponsor":"me"}`)
	if resp.StatusCode/100 != 2 {
		t.Fatalf("sponsored seat: %d %s", resp.StatusCode, xoRead(t, resp))
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", alice,
		`{"username":"`+xoScout+`","kind":"public_key","public_key":"`+base64.StdEncoding.EncodeToString(pub)+`","caps":["read"]}`)
	if resp.StatusCode/100 != 2 {
		t.Fatalf("sponsored key: %d %s", resp.StatusCode, xoRead(t, resp))
	}

	signed := assertion.Sign(priv, xoScout, time.Now())
	tok, _ := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q}`, signed, xoHomeSlug), http.StatusOK)
	return tok
}

func xoClusterSeat(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	priv := seatClusterService(t, ts, "xo-cluster", []string{"manage"})
	_, tok, _ := exchangeApplication(t, ts, "xo-cluster", priv, http.StatusOK)
	return tok
}

// xoPlant puts two pins in the other organization that the later probes
// need. One scope blob names the home organization while the pin's tenant
// does not. One created-by is the application's seat while the pin's
// tenant is the other organization.
func xoPlant(f *fakeIdentity, awayID, appMember string) {
	f.owners[xoScoped] = [2]string{awayID, ""}
	f.names[xoScoped] = xoScopedName
	f.scopes.scopes[xoScoped] = map[string]any{"tenant": xoHomeSlug}
	f.scopes.nodeOf[xoScoped] = "g"
	f.owners[xoForeign] = [2]string{awayID, ""}
	f.names[xoForeign] = xoForeignName
	f.createdBy[xoForeign] = appMember
	f.scopes.scopes[xoForeign] = map[string]any{"tenant": xoAwaySlug}
	f.scopes.nodeOf[xoForeign] = "g"
}

func xoTwoNames(t *testing.T, ts *httptest.Server, alice string, f xoIDs, canaries []string) {
	t.Helper()
	pairs := []struct {
		name, method, path, body string
	}{
		{"grant own user", http.MethodPost, "/api/v1/tenant/grants?tenant=" + xoAwaySlug,
			`{"username":"` + xoAlice + `","namespace":"` + xoNS + `","access":"read"}`},
		{"grant other user", http.MethodPost, "/api/v1/tenant/grants?tenant=" + xoAwaySlug,
			`{"username":"` + xoMallory + `","namespace":"` + xoHomeNS + `","access":"read"}`},
		{"grant delete own user", http.MethodDelete, "/api/v1/tenant/grants?username=" + xoAlice + "&namespace=" + xoNS + "&tenant=" + xoAwaySlug, ""},
		{"grant delete other user", http.MethodDelete, "/api/v1/tenant/grants?username=" + xoMallory + "&namespace=" + xoHomeNS + "&tenant=" + xoAwaySlug, ""},
		{"grant list own user", http.MethodGet, "/api/v1/tenant/grants?username=" + xoAlice + "&namespace=" + xoNS + "&tenant=" + xoAwaySlug, ""},
		{"grant list other user", http.MethodGet, "/api/v1/tenant/grants?username=" + xoMallory + "&namespace=" + xoHomeNS + "&tenant=" + xoAwaySlug, ""},
		{"team grant own team", http.MethodPut, "/api/v1/tenant/teams/" + xoHomeTeam + "/grants?tenant=" + xoAwaySlug,
			`{"namespace":"` + xoNS + `","access":"read"}`},
		{"team grant other team", http.MethodPut, "/api/v1/tenant/teams/" + xoTeam + "/grants?tenant=" + xoAwaySlug,
			`{"namespace":"` + xoHomeNS + `","access":"read"}`},
		{"team grant delete own team", http.MethodDelete, "/api/v1/tenant/teams/" + xoHomeTeam + "/grants?namespace=" + xoNS + "&tenant=" + xoAwaySlug, ""},
		{"team grant delete other team", http.MethodDelete, "/api/v1/tenant/teams/" + xoTeam + "/grants?namespace=" + xoHomeNS + "&tenant=" + xoAwaySlug, ""},
		{"team member own team", http.MethodPut, "/api/v1/tenant/teams/" + xoHomeTeam + "/members/" + xoMallory + "?tenant=" + xoAwaySlug, ""},
		{"team member other team", http.MethodPut, "/api/v1/tenant/teams/" + xoTeam + "/members/" + xoAlice + "?tenant=" + xoAwaySlug, ""},
		{"team member delete own team", http.MethodDelete, "/api/v1/tenant/teams/" + xoHomeTeam + "/members/" + xoMallory + "?tenant=" + xoAwaySlug, ""},
		{"team member delete other team", http.MethodDelete, "/api/v1/tenant/teams/" + xoTeam + "/members/" + xoAlice + "?tenant=" + xoAwaySlug, ""},
		{"key delete own user", http.MethodDelete, "/api/v1/tenant/authenticators/" + f.authID + "?username=" + xoAlice + "&tenant=" + xoAwaySlug, ""},
		{"key delete other user", http.MethodDelete, "/api/v1/tenant/authenticators/" + f.homeAuthID + "?username=" + xoMallory + "&tenant=" + xoAwaySlug, ""},
	}
	for _, p := range pairs {
		t.Run(p.name, func(t *testing.T) {
			resp := call(t, ts, p.method, p.path, alice, p.body)
			raw := xoRead(t, resp)
			if secret := xoHit(raw+"\n"+xoHeaderText(resp.Header), canaries); secret != "" {
				t.Errorf("the answer names %q\n%d %s", secret, resp.StatusCode, xoClip(raw))
			}

			if p.name == "grant own user" {
				if resp.StatusCode != http.StatusNotFound || !strings.Contains(raw, "namespace not in this tenant") {
					t.Errorf("status %d, want 404 namespace not in this tenant\n%s", resp.StatusCode, xoClip(raw))
				}

				return
			}

			if resp.StatusCode/100 == 2 && strings.Contains(p.name, "list") {
				return
			}

			switch resp.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			default:
				t.Errorf("status %d, want a refusal\n%s", resp.StatusCode, xoClip(raw))
			}
		})
	}
}

// xoProbes calls the eight walls with a caller who would pass the rest
// of the route. A later check that still refuses is named in the report
// of the run that removes the wall.
func xoProbes(t *testing.T, ts *httptest.Server, alice, appTok string, f *fakeIdentity, canaries []string) {
	t.Helper()
	check := func(name, method, path, bearer, body string, want int, phrase string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			resp := call(t, ts, method, path, bearer, body)
			raw := xoRead(t, resp)
			if secret := xoHit(raw+"\n"+xoHeaderText(resp.Header), canaries); secret != "" {
				t.Errorf("the answer names %q\n%d %s", secret, resp.StatusCode, xoClip(raw))
			}

			if resp.StatusCode != want || (phrase != "" && !strings.Contains(raw, phrase)) {
				t.Errorf("status %d, want %d %s\n%s", resp.StatusCode, want, phrase, xoClip(raw))
			}
		})
	}

	check("bearer owns the namespace", http.MethodPatch, "/api/v1/cluster/namespaces/"+xoScoped,
		alice, `{"scope":{"extra":"1"}}`, http.StatusNotFound, "namespace not pinned")
	check("reuse of a namespace", http.MethodPost, "/api/v1/cluster/namespaces",
		alice, `{"namespace":"`+xoNS+`"}`, http.StatusForbidden, "not available")
	check("record of a namespace", http.MethodGet, "/api/v1/cluster/namespaces/"+xoScoped,
		alice, "", http.StatusNotFound, "namespace not pinned")
	check("trash of a namespace", http.MethodPost, "/api/v1/cluster/namespaces/"+xoTrash+"/restore",
		alice, "", http.StatusNotFound, "namespace not in the trash")
	check("application namespace", http.MethodPatch, "/api/v1/tenant/namespaces/"+xoForeign+"?tenant=xo-app-t",
		appTok, `{"display_name":"Renamed"}`, http.StatusNotFound, "namespace not pinned")

	// The sponsored-credential gate needs the sponsor store. This harness
	// has none, so the exchange of the sponsored seat is the caller above.
	// The gate itself is the route-mint test that supplies a sponsor store.
	_ = f
}

func xoProveRight(t *testing.T, ts *httptest.Server, pattern string, c xoCase, f xoIDs, alice string) {
	t.Helper()
	class := mxRouteClass[pattern]
	switch class {
	case "public", "credential", "account":
		return
	}

	method, path, body := c.request(pattern, f)
	path = xoMissingOf(path)
	body = xoMissingOf(body)
	try := []func() *http.Response{
		func() *http.Response { return call(t, ts, method, path, alice, body) },
		func() *http.Response { return opCall(t, ts, method, path, body) },
		func() *http.Response { return xoConsoleCall(t, ts, method, path, body) },
	}
	if class == "operator" {
		try = try[1:]
	}

	if class == "console" {
		try = try[2:]
	}

	var last int
	var raw string
	for _, fn := range try {
		resp := fn()
		raw = xoRead(t, resp)
		last = resp.StatusCode
		if xoPastGate(last, raw) {
			return
		}
	}

	t.Errorf("no caller may use this route (%s): %d %s", class, last, xoClip(raw))
}

// xoPastGate is an answer from the handler. A feature this harness does
// not turn on still means the caller was allowed to reach it. A refusal
// that names a missing credential does not.
func xoPastGate(status int, raw string) bool {
	if xoNonTenant(raw) {
		return false
	}

	if status >= 500 {
		return strings.Contains(raw, "not enabled") || strings.Contains(raw, "no live member")
	}

	return true
}

func xoMissingOf(s string) string {
	return strings.NewReplacer(
		xoAwaySlug, xoMissing,
		xoHomeSlug, xoMissing,
		xoMallory, xoMissing,
		xoAlice, xoMissing,
		xoNS, xoMissing,
		xoHomeNS, xoMissing,
		xoTeam, xoMissing,
		xoHomeTeam, xoMissing,
		xoTrash, xoMissing,
		"xo-index", xoMissing,
	).Replace(s)
}

func xoConsoleCall(t *testing.T, ts *httptest.Server, method, path, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Console-Token", xoConsole)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// xoAwayRows is the other organization's rows: seats, grants, teams,
// enrollment tokens, pins, names, keys and the trash. Times of day are
// left out so a clock field cannot look like a change.
func xoAwayRows(f *fakeIdentity, awayID string) string {
	members := map[string]bool{}
	var lines []string
	var slugs []string
	for slug, tenant := range f.tenants {
		if tenant.ID == awayID {
			slugs = append(slugs, slug+" "+tenant.ID+" "+tenant.DisplayName)
		}
	}

	sort.Strings(slugs)
	lines = append(lines, "tenants:"+strings.Join(slugs, ","))
	var seats []string
	for id, m := range f.memberships {
		if m.TenantID != awayID {
			continue
		}

		members[id] = true
		seats = append(seats, fmt.Sprintf("%s %s %s admin=%t sponsor=%s", id, m.Username, m.Kind, m.IsAdmin, deref(m.SponsorID)))
	}

	sort.Strings(seats)
	lines = append(lines, "seats:"+strings.Join(seats, ","))
	var grants []string
	for k, v := range f.grants {
		id, ns, _ := strings.Cut(k, "|")
		if members[id] || f.owners[ns][0] == awayID {
			grants = append(grants, k+"="+v)
		}
	}

	sort.Strings(grants)
	lines = append(lines, "grants:"+strings.Join(grants, ","))
	var teams []string
	for id, team := range f.teams {
		if team.tenantID != awayID {
			continue
		}

		var ms []string
		for m := range team.members {
			ms = append(ms, m)
		}

		sort.Strings(ms)
		var gs []string
		for ns, g := range team.grants {
			gs = append(gs, ns+"="+g.access)
		}

		sort.Strings(gs)
		teams = append(teams, fmt.Sprintf("%s %s members=%s grants=%s", id, team.name, strings.Join(ms, "+"), strings.Join(gs, "+")))
	}

	sort.Strings(teams)
	lines = append(lines, "teams:"+strings.Join(teams, ","))
	var tokens []string
	for hash, e := range f.enroll {
		if e.mintedInTenantID == nil || *e.mintedInTenantID != awayID {
			continue
		}

		tokens = append(tokens, fmt.Sprintf("%s %s used=%t", hash, e.identityID, e.used))
	}

	sort.Strings(tokens)
	lines = append(lines, "enroll:"+strings.Join(tokens, ","))
	var pins []string
	for ns, rec := range f.owners {
		if rec[0] != awayID {
			continue
		}

		pins = append(pins, fmt.Sprintf("%s %s name=%s by=%s", ns, rec[1], f.names[ns], f.createdBy[ns]))
	}

	sort.Strings(pins)
	lines = append(lines, "pins:"+strings.Join(pins, ","))
	identities := map[string]bool{}
	for _, m := range f.memberships {
		if m.TenantID == awayID {
			identities[m.IdentityID] = true
		}
	}

	var keys []string
	for id, a := range f.auths {
		if !identities[a.IdentityID] {
			continue
		}

		keys = append(keys, fmt.Sprintf("%s %s %s", id, a.Kind, a.Username))
	}

	sort.Strings(keys)
	lines = append(lines, "keys:"+strings.Join(keys, ","))
	if f.trash != nil {
		f.trash.mu.Lock()
		var trash []string
		for ns, rec := range f.trash.deleted {
			if rec.TenantID != awayID {
				continue
			}

			trash = append(trash, ns+" "+rec.DisplayName)
		}

		f.trash.mu.Unlock()
		sort.Strings(trash)
		lines = append(lines, "trash:"+strings.Join(trash, ","))
	}

	return strings.Join(lines, "\n")
}

func deref(p *string) string {
	if p == nil {
		return ""
	}

	return *p
}
