package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// Account display facts (RFC-0031) over the REAL store (TEST_PG_DSN;
// skips without it). An account's username is opaque
// (acct-<local>-<hash>, and it stays the identity's name), so the
// directory records what the VERIFIED id_token says about the person —
// the email when email_verified, given_name, family_name, name and
// preferred_username — for members to tell each other apart.
// The oracles: recorded at sign-in, refreshed on the next, an unverified
// email never recorded, no route body writes them, and no tenant sees
// another tenant's people.

// personAs mints an id_token for who with the given extra claims (the
// subject is who-<run>, so the same who is the same account).
func (r *accountRig) personAs(t *testing.T, who string, claims map[string]string) string {
	t.Helper()
	return r.mintSubject(t, localdevidp.Subject{User: who + "-" + r.run, Claims: claims}, 0)
}

// memberFacts lists the tenant's members as acting and answers each
// username's {email, display_name}.
func (r *accountRig) memberFacts(t *testing.T, acting string) map[string][2]string {
	t.Helper()
	out := r.mustDo(t, http.MethodGet, "/api/v1/tenant/members", acting, "", http.StatusOK)
	facts := map[string][2]string{}
	members, _ := out["members"].([]any)
	for _, raw := range members {
		m, _ := raw.(map[string]any)
		username, _ := m["username"].(string)
		email, _ := m["email"].(string)
		name, _ := m["display_name"].(string)
		facts[username] = [2]string{email, name}
	}

	return facts
}

// memberRow answers username's row in the listing acting reads.
func (r *accountRig) memberRow(t *testing.T, acting, username string) map[string]any {
	t.Helper()
	out := r.mustDo(t, http.MethodGet, "/api/v1/tenant/members", acting, "", http.StatusOK)
	members, _ := out["members"].([]any)
	for _, raw := range members {
		if m, _ := raw.(map[string]any); m["username"] == username {
			return m
		}
	}

	t.Fatalf("%s not listed: %v", username, out)
	return nil
}

// usernameOf answers the account's username (GET /api/v1/account).
func (r *accountRig) usernameOf(t *testing.T, idToken string) string {
	t.Helper()
	view := r.mustDo(t, http.MethodGet, "/api/v1/account", idToken, "", http.StatusOK)
	u, _ := view["username"].(string)
	if u == "" {
		t.Fatalf("no account: %v", view)
	}

	return u
}

// TestAccountDisplayFactsRecordedAndRefreshed: the account's sign-in
// records the verified email, the names and the provider handle, and
// display_name is "given family"; the next sign-in (an exchange)
// refreshes them, with name standing in when there is no given or family
// name. The username never changes.
func TestAccountDisplayFactsRecordedAndRefreshed(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	acme := "acme-" + r.run
	ana := r.personAs(t, "ana", map[string]string{
		"email": r.email("ana"), "email_verified": "true", "preferred_username": "ana.q", "given_name": "Ana", "family_name": "Quinn",
	})
	r.createTenant(t, ana, acme)
	anaActing, _ := r.acting(t, ana, acme)
	username := r.usernameOf(t, ana)
	if !strings.HasPrefix(username, "acct-") {
		t.Fatalf("the account's username is %q, want acct-…", username)
	}

	if got := r.memberFacts(t, anaActing)[username]; got != [2]string{r.email("ana"), "Ana Quinn"} {
		t.Fatalf("after sign-in: %v", got)
	}

	row := r.memberRow(t, anaActing, username)
	if row["given_name"] != "Ana" || row["family_name"] != "Quinn" || row["provider_username"] != "ana.q" {
		t.Fatalf("the recorded names: %v", row)
	}

	// A later sign-in with a new address and only a name: refreshed.
	renamed := r.personAs(t, "ana", map[string]string{
		"email": "ana.new-" + r.run + "@example.test", "email_verified": "true", "name": "Ana Q.",
	})
	r.acting(t, renamed, acme)
	if got := r.memberFacts(t, anaActing)[username]; got != [2]string{"ana.new-" + r.run + "@example.test", "Ana Q."} {
		t.Fatalf("after a refreshing sign-in: %v", got)
	}

	row = r.memberRow(t, anaActing, username)
	if row["given_name"] != nil || row["provider_username"] != nil || r.usernameOf(t, renamed) != username {
		t.Fatalf("after a refreshing sign-in: %v", row)
	}
}

// TestAccountUnverifiedEmailNotRecorded: an email the provider does not
// vouch for is never recorded, and a later unverified token clears one
// that was: the facts are what the LATEST token proves.
func TestAccountUnverifiedEmailNotRecorded(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	acme := "acme-" + r.run
	ana := r.personAs(t, "ana", map[string]string{"email": r.email("ana"), "name": "ana"})
	r.createTenant(t, ana, acme)
	anaActing, _ := r.acting(t, ana, acme)
	username := r.usernameOf(t, ana)

	if got := r.memberFacts(t, anaActing)[username]; got != [2]string{"", "ana"} {
		t.Fatalf("unverified email: %v", got)
	}

	verified := r.personAs(t, "ana", map[string]string{"email": r.email("ana"), "email_verified": "true", "name": "ana"})
	r.mustDo(t, http.MethodPost, "/api/v1/account", verified, "", http.StatusOK)
	if got := r.memberFacts(t, anaActing)[username]; got[0] != r.email("ana") {
		t.Fatalf("verified email after POST /account: %v", got)
	}

	unverified := r.personAs(t, "ana", map[string]string{"email": r.email("ana"), "email_verified": "false", "name": "ana"})
	r.acting(t, unverified, acme)
	if got := r.memberFacts(t, anaActing)[username]; got[0] != "" {
		t.Fatalf("an unverified sign-in kept the email: %v", got)
	}
}

// TestAccountDisplayFactsNotWritable: no route body sets the facts. The
// account routes ignore body fields; seating, admin flips and invitation
// labels never reach them; a member seated by hand has none.
func TestAccountDisplayFactsNotWritable(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	acme := "acme-" + r.run
	ana := r.personAs(t, "ana", map[string]string{"name": "ana"})
	r.createTenant(t, ana, acme)
	anaActing, _ := r.acting(t, ana, acme)
	username := r.usernameOf(t, ana)
	spoof := `"email":"ceo@example.test","display_name":"The CEO","provider_email":"ceo@example.test","provider_display_name":"The CEO","labels":{"email":"ceo@example.test"}`

	// The account's own routes, with spoofed fields in the body.
	r.mustDo(t, http.MethodPost, "/api/v1/account", ana, `{`+spoof+`}`, http.StatusOK)
	r.mustDo(t, http.MethodPost, "/api/v1/account/tenants", ana, `{"display_name":"T2",`+spoof+`}`, http.StatusCreated)

	// The tenant plane: seat a member and flip an admin flag with them.
	seat := r.mustDo(t, http.MethodPost, "/api/v1/tenant/members", anaActing, `{"username":"zed","kind":"service",`+spoof+`}`, http.StatusOK)
	zed, _ := seat["username"].(string)
	r.mustDo(t, http.MethodPatch, "/api/v1/tenant/members/"+zed, anaActing, `{"is_admin":false,`+spoof+`}`, http.StatusOK)

	// An agent invitation whose labels claim an email (labels are the one
	// identity field a minter writes), redeemed into a seat. An id_token
	// session mints no invitation, so the operator mints it.
	resp := opCall(t, r.ts, http.MethodPost, "/api/v1/tenant/invitations?tenant="+acme,
		`{"kind":"agent","caps":["read"],"labels":{"email":"ceo@example.test","display_name":"The CEO"}}`)
	var minted struct {
		Token string `json:"token"`
	}
	decode(t, resp, &minted)
	key := newInvitedKey(t)
	if got := call(t, r.ts, http.MethodPost, "/auth/enroll", "", redeemBody(minted.Token, key, "k", key.proof(minted.Token), "")); got.StatusCode/100 != 2 {
		t.Fatalf("redeem the labelled invitation: %d %s", got.StatusCode, bodyOf(t, got))
	}

	facts := r.memberFacts(t, anaActing)
	if len(facts) != 3 {
		t.Fatalf("want ana, zed and the agent: %v", facts)
	}

	for who, got := range facts {
		want := [2]string{}
		if who == username {
			want = [2]string{"", "ana"}
		}

		if got != want {
			t.Fatalf("%s carries %v after spoofed bodies, want %v", who, got, want)
		}
	}

	if _, ok := facts[zed]; !ok {
		t.Fatalf("zed missing: %v", facts)
	}
}

// TestAccountDisplayFactsStayInTheTenant: an admin of another tenant
// never sees this tenant's people; a non-admin member lists their own
// tenant's people by name and email but no
// more of them, and the graph still shows them only their own seat.
func TestAccountDisplayFactsStayInTheTenant(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	acme, globex := "acme-"+r.run, "globex-"+r.run
	ana := r.person(t, "ana")
	cat := r.person(t, "cat")
	bob := r.person(t, "bob")
	r.createTenant(t, ana, acme)
	r.createTenant(t, cat, globex)
	anaActing, _ := r.acting(t, ana, acme)
	catActing, _ := r.acting(t, cat, globex)
	tok, _ := r.invite(t, anaActing, `{}`)
	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", bob, `{"token":"`+tok+`"}`, http.StatusOK)
	bobActing, _ := r.acting(t, bob, acme)

	// Cat, admin of globex: neither globex's listing nor graph names ana
	// or bob, and acme's listing is out of reach.
	for _, path := range []string{"/api/v1/tenant/members", "/api/v1/tenant/graph"} {
		resp := call(t, r.ts, http.MethodGet, path, catActing, "")
		body := bodyOf(t, resp)
		if strings.Contains(body, r.email("ana")) || strings.Contains(body, r.email("bob")) {
			t.Fatalf("globex's %s shows acme's people: %s", path, body)
		}
	}

	if got, _ := r.do(t, http.MethodGet, "/api/v1/tenant/members?tenant="+acme, catActing, ""); got == http.StatusOK {
		body := bodyOf(t, call(t, r.ts, http.MethodGet, "/api/v1/tenant/members?tenant="+acme, catActing, ""))
		if strings.Contains(body, r.email("ana")) {
			t.Fatalf("cat reads acme's members: %s", body)
		}
	}

	// Bob, a member of acme: the listing shows
	// acme's people by name and email, the directory view only (no ids,
	// sponsors or provenance); the graph keeps to his own seat, so other
	// members' credentials, grants and sessions stay out of reach.
	directory := r.memberFacts(t, bobActing)
	if directory[r.usernameOf(t, ana)][0] != r.email("ana") || directory[r.usernameOf(t, bob)][0] != r.email("bob") {
		t.Fatalf("bob's directory: %v", directory)
	}

	listing := bodyOf(t, call(t, r.ts, http.MethodGet, "/api/v1/tenant/members", bobActing, ""))
	for _, field := range []string{`"id"`, `"identity_id"`, `"tenant_id"`, `"sponsor`, `"invited_by"`, `"created_by"`, `"act_as"`} {
		if strings.Contains(listing, field) {
			t.Fatalf("a member's listing carries %s: %s", field, listing)
		}
	}

	graph := bodyOf(t, call(t, r.ts, http.MethodGet, "/api/v1/tenant/graph", bobActing, ""))
	if strings.Contains(graph, r.email("ana")) || !strings.Contains(graph, r.email("bob")) {
		t.Fatalf("bob's graph: %s", graph)
	}

	// Ana, acme's admin, sees both of acme's people.
	all := r.memberFacts(t, anaActing)
	if all[r.usernameOf(t, ana)][0] != r.email("ana") || all[r.usernameOf(t, bob)][0] != r.email("bob") {
		t.Fatalf("acme's admin listing: %v", all)
	}
}
