package api_test

// TestOtherOrganizationEveryRoute is the generated cross-organization
// test named in docs/cluster/PERMISSIONS.md. A caller of one organization
// calls every route in Handler() with the ids and names of another.
// A route with no case fails. An answer about the other organization is
// a refusal (401, 403 or 404). No answer carries a display name, an id
// or a secret of that organization. A list of the caller's own
// organization may answer 200: the tenant query carries the other name
// and must not move the caller. A create with no object of the other
// organization stays in the caller's organization. Revoking an enrollment
// token answers 204 with an empty body, the same answer as a token the
// caller does not hold.

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

const (
	xoHomeSlug = "xo-home"
	xoHomeName = "XoHomeDisplay"
	xoAwaySlug = "xo-away"
	xoAwayName = "XoAwayDisplay"
	xoAlice    = "xo-alice"
	xoMallory  = "xo-mallory"
	xoNS       = "xo-orders"
	xoNSName   = "XoOrdersDisplay"
	xoTeam     = "xo-team"
	xoAwayPass = "away-secret-phrase"
	xoHidden   = "xo-hidden@away.test"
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

	ts, _, _, _ := identityHarnessWithConsole(t, "xo-console-token-0123456789abcdef")
	away := xoMake(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"`+xoAwaySlug+`","display_name":"`+xoAwayName+`","admin":{"username":"`+xoMallory+`","password":"`+xoAwayPass+`"}}`), "away")
	xoMake(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"`+xoHomeSlug+`","display_name":"`+xoHomeName+`","admin":{"username":"`+xoAlice+`","password":"home-secret-phrase"}}`), "home")
	xoMake(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant="+xoAwaySlug,
		`{"namespace":"`+xoNS+`","display_name":"`+xoNSName+`"}`), "namespace")

	mallory, _ := exchange(t, ts, `{"username":"`+xoMallory+`","password":"`+xoAwayPass+`"}`, http.StatusOK)
	xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", mallory, `{"name":"`+xoTeam+`"}`), "team")
	issued := xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", mallory,
		`{"username":"`+xoMallory+`","kind":"api_key","label":"etl"}`), "api key")
	inv := xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/invitations", mallory,
		`{"kind":"agent","caps":["read"]}`), "invitation")
	person := xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/person-invitations", mallory,
		`{"email":"`+xoHidden+`"}`), "person invitation")
	enrolled := xoMake(t, call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", mallory,
		`{"username":"`+xoMallory+`","caps":["read"]}`), "enrollment token")

	alice, _ := exchange(t, ts, `{"username":"`+xoAlice+`","password":"home-secret-phrase"}`, http.StatusOK)
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	msg := base64.StdEncoding.EncodeToString([]byte("ping"))
	sig := base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
	revoke := xoStr(enrolled, "token")
	if revoke == "" {
		revoke = "en_not-the-secret"
	}

	ids := xoIDs{
		authID:     xoStr(issued, "authenticator", "id"),
		invID:      xoStr(inv, "invitation", "id"),
		personID:   xoStr(person, "invitation", "id"),
		enrollBody: `{"token":"en_not-the-secret","public_key":"` + base64.StdEncoding.EncodeToString(pub) + `","alg":"ed25519","label":"laptop"}`,
		verifyBody: `{"username":"` + xoMallory + `","message":"` + msg + `","signature":"` + sig + `"}`,
		revokeBody: `{"token":"` + revoke + `"}`,
	}
	if ids.authID == "" {
		ids.authID = "xo-auth"
	}

	if ids.invID == "" {
		ids.invID = "xo-invitation"
	}

	if ids.personID == "" {
		ids.personID = "xo-person"
	}

	canaries := []string{
		xoAwayName,
		xoNSName,
		xoAwayPass,
		xoHidden,
		xoStr(away, "tenant", "id"),
		xoStr(away, "admin", "id"),
		xoStr(issued, "key"),
		xoStr(inv, "token"),
		revoke,
	}

	var homeFirst, rest []string
	for _, pattern := range routes {
		if c := xoCases[pattern]; c.home || c.open {
			homeFirst = append(homeFirst, pattern)
			continue
		}

		rest = append(rest, pattern)
	}

	for _, pattern := range append(homeFirst, rest...) {
		t.Run(pattern, func(t *testing.T) {
			c := xoCases[pattern]
			method, path, body := c.request(pattern, ids)
			resp := call(t, ts, method, path, alice, body)
			raw := xoRead(t, resp)
			if secret := xoHit(raw, canaries); secret != "" {
				t.Errorf("the answer names %q\n%d %s", secret, resp.StatusCode, xoClip(raw))
			}

			switch {
			case c.open:
				if resp.StatusCode >= 500 {
					t.Errorf("status %d\n%s", resp.StatusCode, xoClip(raw))
				}
			case c.home, c.bound:
				if resp.StatusCode/100 != 2 {
					t.Errorf("the caller's own route answered %d\n%s", resp.StatusCode, xoClip(raw))
				}

				own := []string{xoAwaySlug}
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
				switch resp.StatusCode {
				case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
				default:
					t.Errorf("status %d, want a refusal\n%s", resp.StatusCode, xoClip(raw))
				}
			}
		})
	}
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
		if s != "" && strings.Contains(body, s) {
			return s
		}
	}

	return ""
}

func xoClip(s string) string {
	if len(s) > 400 {
		return s[:400]
	}

	return s
}
