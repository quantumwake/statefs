package api_test

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// Regression oracles for the independent review of the account work.
// Each reproduced a defect against a real Postgres before its fix; each
// now asserts the fixed behaviour.

// HIGH 1: a stranger may not create a tenant under a slug a trusted
// issuer allowlists, and a self-service tenant that holds such a slug
// anyway (created before the fix) never receives a mapped seat.
func TestReview11SquatAllowlistedSlug(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	eve := r.person(t, "eve")
	mapped := "mapped-" + r.run

	got, out := r.do(t, http.MethodPost, "/api/v1/account/tenants", eve, `{"display_name":"x","slug":"`+mapped+`"}`)
	if got != http.StatusConflict || code(out) != "slug_taken" {
		t.Fatalf("an allowlisted slug was creatable: %d %v", got, out)
	}

	// The pre-fix state, written directly: eve's self-service tenant under
	// the allowlisted slug. A mapped user is refused, never seated there.
	r.mustDo(t, http.MethodPost, "/api/v1/account", eve, "", http.StatusOK)
	view := r.mustDo(t, http.MethodGet, "/api/v1/account", eve, "", http.StatusOK)
	eveID, _, err := r.store.AccountByMaterial(context.Background(),
		auth.BindingMaterial(map[string]string{"iss": r.iss, "account": "eve-" + r.run}))
	if err != nil || view["exists"] != true {
		t.Fatalf("eve's account: %v %v", view, err)
	}

	if _, err := r.store.CreateAccountTenant(context.Background(), eveID.ID, mapped, "squat", 3); err != nil {
		t.Fatal(err)
	}

	zed := r.mint(t, "zed-"+r.run, mapped, nil)
	mustRefuseUniformly(t, r.ts, idTokenBody(zed))

	eveActing, _ := r.acting(t, eve, mapped)
	members := r.mustDo(t, http.MethodGet, "/api/v1/tenant/members", eveActing, "", http.StatusOK)
	if list, _ := members["members"].([]any); len(list) != 1 {
		t.Fatalf("the squatted tenant holds %v", list)
	}
}

// HIGH 2: a self-service admin never pulls an existing identity into its
// tenant, cannot tell an existing name from a free one, cannot squat a
// global name, and cannot read another tenant's credential metadata.
func TestReview11PullForeignIdentity(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ctx := context.Background()
	corp, err := r.store.CreateTenant(ctx, "corp-"+r.run, "corp", nil)
	if err != nil {
		t.Fatal(err)
	}

	hash, _ := auth.HashPassword("pw")
	vic, _ := r.store.CreateIdentity(ctx, "victim-"+r.run, "person", nil)
	_ = r.store.SetPassword(ctx, vic.ID, hash, corp.ID, nil)
	_, _ = r.store.AddMembership(ctx, vic.ID, corp.ID, false, nil)
	boss, _ := r.store.CreateIdentity(ctx, "boss-"+r.run, "person", nil)
	_ = r.store.SetPassword(ctx, boss.ID, hash, corp.ID, nil)
	_, _ = r.store.AddMembership(ctx, boss.ID, corp.ID, true, nil)

	eve := r.person(t, "eve")
	evil := "evil-" + r.run
	r.createTenant(t, eve, evil)
	eveActing, _ := r.acting(t, eve, evil)

	// An existing name and a free one answer identically (a person needs
	// a password, which an id_token session cannot set).
	gotUnknown, outUnknown := r.do(t, http.MethodPost, "/api/v1/tenant/members", eveActing, `{"username":"nobody-`+r.run+`"}`)
	gotKnown, outKnown := r.do(t, http.MethodPost, "/api/v1/tenant/members", eveActing, `{"username":"victim-`+r.run+`"}`)
	if gotUnknown != gotKnown || fmt.Sprint(outUnknown) != fmt.Sprint(outKnown) || gotKnown == http.StatusOK {
		t.Fatalf("unknown %d %v vs existing %d %v", gotUnknown, outUnknown, gotKnown, outKnown)
	}

	// A service under the victim's name is a NEW identity in evil's
	// namespace; the victim is untouched.
	out := r.mustDo(t, http.MethodPost, "/api/v1/tenant/members", eveActing, `{"username":"victim-`+r.run+`","kind":"service"}`, http.StatusOK)
	if out["username"] != evil+".victim-"+r.run || out["prefixed"] != true {
		t.Fatalf("the final name is not answered: %v", out)
	}

	if m, _ := out["member"].(map[string]any); m["username"] != evil+".victim-"+r.run || m["identity_id"] == vic.ID {
		t.Fatalf("seating answered %v", out)
	}

	if seats, _ := r.store.MembershipsOf(ctx, vic.ID); len(seats) != 1 {
		t.Fatalf("the victim holds %d seats", len(seats))
	}

	exchange(t, r.ts, `{"username":"victim-`+r.run+`","password":"pw"}`, http.StatusOK)
	bossActing, _ := exchange(t, r.ts, `{"username":"boss-`+r.run+`","password":"pw","tenant":"corp-`+r.run+`"}`, http.StatusOK)
	r.mustDo(t, http.MethodPost, "/api/v1/tenant/members/victim-"+r.run+"/password", bossActing, `{"password":"new-pw-123456"}`, http.StatusOK)

	// The victim is no member of evil: nothing to list.
	if got, _ := r.do(t, http.MethodGet, "/api/v1/tenant/authenticators?username=victim-"+r.run, eveActing, ""); got != http.StatusNotFound {
		t.Fatalf("evil listed the victim's authenticators: %d", got)
	}

	// No global name is squatted.
	r.mustDo(t, http.MethodPost, "/api/v1/tenant/members", eveActing, `{"username":"squat-`+r.run+`","kind":"service"}`, http.StatusOK)
	if _, exists, _ := r.store.IdentityByUsername(ctx, "squat-"+r.run); exists {
		t.Fatal("a self-service admin created a global username")
	}
}

// HIGH 2(c): an admin lists another member's credentials minted through
// ITS tenant only, never those minted in another tenant the same identity
// is seated in.
func TestAuthenticatorListingStopsAtTheTenantEdge(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ctx := context.Background()
	one, _ := r.store.CreateTenant(ctx, "one-"+r.run, "one", nil)
	two, _ := r.store.CreateTenant(ctx, "two-"+r.run, "two", nil)
	hash, _ := auth.HashPassword("pw")
	admin, _ := r.store.CreateIdentity(ctx, "admin1-"+r.run, "person", nil)
	_ = r.store.SetPassword(ctx, admin.ID, hash, one.ID, nil)
	_, _ = r.store.AddMembership(ctx, admin.ID, one.ID, true, nil)
	dual, _ := r.store.CreateIdentity(ctx, "dual-"+r.run, "service", nil)
	_, _ = r.store.AddMembership(ctx, dual.ID, one.ID, false, nil)
	_, _ = r.store.AddMembership(ctx, dual.ID, two.ID, false, nil)
	if _, err := r.store.AddAuthenticator(ctx, dual.ID, api.KindAPIKey, "", "hash-two-"+r.run, "sk_two", "minted in two", auth.DefaultCaps, &two.ID, nil, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := r.store.AddAuthenticator(ctx, dual.ID, api.KindAPIKey, "", "hash-one-"+r.run, "sk_one", "minted in one", auth.DefaultCaps, &one.ID, nil, nil); err != nil {
		t.Fatal(err)
	}

	adminActing, _ := exchange(t, r.ts, `{"username":"admin1-`+r.run+`","password":"pw","tenant":"one-`+r.run+`"}`, http.StatusOK)
	out := r.mustDo(t, http.MethodGet, "/api/v1/tenant/authenticators?username=dual-"+r.run, adminActing, "", http.StatusOK)
	list, _ := out["authenticators"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["label"] != "minted in one" {
		t.Fatalf("tenant one's admin lists %v", list)
	}
}

// MEDIUM 3: a removed, demoted or departed admin's token mints nothing,
// and the invitations it minted before are dead.
func TestReview11RemovedAdminReenters(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ana, bob, dan := r.person(t, "ana"), r.person(t, "bob"), r.person(t, "dan")
	acme := "acme-" + r.run
	r.createTenant(t, ana, acme)
	anaActing, _ := r.acting(t, ana, acme)
	for _, who := range []string{bob, dan} {
		tok, _ := r.invite(t, anaActing, `{"admin":true}`)
		r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", who, `{"token":"`+tok+`"}`, http.StatusOK)
	}

	bobActing, bobOut := r.acting(t, bob, acme)
	danActing, danOut := r.acting(t, dan, acme)
	bobUser, _ := claimsOf(t, bobOut)["sub"].(string)
	danUser, _ := claimsOf(t, danOut)["sub"].(string)
	bobPre, _ := r.invite(t, bobActing, `{"admin":true}`)
	danPre, _ := r.invite(t, danActing, `{}`)

	// Removal: bob's seat goes; his token mints nothing; his link is dead.
	r.mustDo(t, http.MethodDelete, "/api/v1/tenant/members/"+bobUser, anaActing, "", http.StatusOK)
	if got, _ := r.do(t, http.MethodPost, "/api/v1/tenant/person-invitations", bobActing, `{"admin":true}`); got != http.StatusForbidden {
		t.Fatalf("removed bob minted: %d", got)
	}

	if got, _ := r.do(t, http.MethodGet, "/api/v1/tenant/person-invitations", bobActing, ""); got != http.StatusForbidden {
		t.Fatalf("removed bob listed: %d", got)
	}

	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", bob, `{"token":"`+bobPre+`"}`, http.StatusNotFound)
	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", r.person(t, "eve"), `{"token":"`+bobPre+`"}`, http.StatusNotFound)

	// Demotion: the old token is 401 token_out_of_date. A new exchange
	// is the live seat, and that seat mints nothing. The link is dead.
	r.mustDo(t, http.MethodPatch, "/api/v1/tenant/members/"+danUser, anaActing, `{"is_admin":false}`, http.StatusOK)
	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", r.person(t, "fay"), `{"token":"`+danPre+`"}`, http.StatusNotFound)
	if got, _ := r.do(t, http.MethodPost, "/api/v1/tenant/person-invitations", danActing, `{}`); got != http.StatusUnauthorized {
		t.Fatalf("demoted dan with the old token: %d", got)
	}

	danNow, _ := r.acting(t, dan, acme)
	if got, _ := r.do(t, http.MethodPost, "/api/v1/tenant/person-invitations", danNow, `{}`); got != http.StatusForbidden {
		t.Fatalf("dan after a new exchange minted: %d", got)
	}

	// Leaving: a second admin who leaves takes their links along.
	gil := r.person(t, "gil")
	tok, _ := r.invite(t, anaActing, `{"admin":true}`)
	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", gil, `{"token":"`+tok+`"}`, http.StatusOK)
	gilActing, _ := r.acting(t, gil, acme)
	gilPre, _ := r.invite(t, gilActing, `{}`)
	r.mustDo(t, http.MethodDelete, "/api/v1/account/tenants/"+acme, gil, "", http.StatusNoContent)
	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", r.person(t, "hal"), `{"token":"`+gilPre+`"}`, http.StatusNotFound)

	// The operator mints member invitations only.
	resp := opCall(t, r.ts, http.MethodPost, "/api/v1/tenant/person-invitations?tenant="+acme, `{"admin":true}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("the operator minted an admin invitation: %d", resp.StatusCode)
	}
}

// LOW 4: one account redeeming several invitations into the SAME tenant
// at once (each locks only its own row) gets one seat and already_member,
// never a 500.
func TestPersonInvitationConcurrentRedeemOneAccount(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ana, bob := r.person(t, "ana"), r.person(t, "bob")
	acme := "acme-" + r.run
	r.createTenant(t, ana, acme)
	anaActing, _ := r.acting(t, ana, acme)
	r.mustDo(t, http.MethodPost, "/api/v1/account", bob, "", http.StatusOK)

	const racers = 24
	toks := make([]string, racers)
	for i := range racers {
		toks[i], _ = r.invite(t, anaActing, `{}`)
	}

	codes := make([]int, racers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range racers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			codes[i] = call(t, r.ts, http.MethodPost, "/api/v1/account/invitations/redeem", bob, `{"token":"`+toks[i]+`"}`).StatusCode
		}(i)
	}

	close(start)
	wg.Wait()
	ok := 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
		default:
			t.Fatalf("a racer answered %d (%v)", c, codes)
		}
	}

	if ok != 1 {
		t.Fatalf("%d seats from one account (%v)", ok, codes)
	}
}

// Re-review, follow-up 1: a member seated ONLY in this tenant keeps
// showing every credential to its admin (a password, a legacy unstamped
// key), in the listing and in the graph; a member also seated elsewhere
// shows only what was minted here, in both.
func TestCredentialEdgeListingAndGraph(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ctx := context.Background()
	one, _ := r.store.CreateTenant(ctx, "one-"+r.run, "one", nil)
	two, _ := r.store.CreateTenant(ctx, "two-"+r.run, "two", nil)
	hash, _ := auth.HashPassword("pw")
	admin, _ := r.store.CreateIdentity(ctx, "admin1-"+r.run, "person", nil)
	_ = r.store.SetPassword(ctx, admin.ID, hash, one.ID, nil)
	_, _ = r.store.AddMembership(ctx, admin.ID, one.ID, true, nil)

	solo, _ := r.store.CreateIdentity(ctx, "solo-"+r.run, "person", nil)
	_ = r.store.SetPassword(ctx, solo.ID, hash, one.ID, nil)
	_, _ = r.store.AddMembership(ctx, solo.ID, one.ID, false, nil)
	_, _ = r.store.AddAuthenticator(ctx, solo.ID, api.KindAPIKey, "", "hash-legacy-"+r.run, "sk_leg", "legacy unstamped", auth.DefaultCaps, nil, nil, nil)

	dual, _ := r.store.CreateIdentity(ctx, "dual-"+r.run, "service", nil)
	_, _ = r.store.AddMembership(ctx, dual.ID, one.ID, false, nil)
	_, _ = r.store.AddMembership(ctx, dual.ID, two.ID, false, nil)
	_, _ = r.store.AddAuthenticator(ctx, dual.ID, api.KindAPIKey, "", "hash-d2-"+r.run, "sk_d2", "minted in two", auth.DefaultCaps, &two.ID, nil, nil)
	_, _ = r.store.AddAuthenticator(ctx, dual.ID, api.KindAPIKey, "", "hash-d1-"+r.run, "sk_d1", "minted in one", auth.DefaultCaps, &one.ID, nil, nil)

	adminActing, _ := exchange(t, r.ts, `{"username":"admin1-`+r.run+`","password":"pw","tenant":"one-`+r.run+`"}`, http.StatusOK)
	labels := func(list []any) map[string]bool {
		out := map[string]bool{}
		for _, c := range list {
			m, _ := c.(map[string]any)
			out[fmt.Sprint(m["identity_id"])+"/"+fmt.Sprint(m["kind"])+"/"+fmt.Sprint(m["label"])] = true
		}

		return out
	}

	soloList, _ := r.mustDo(t, http.MethodGet, "/api/v1/tenant/authenticators?username=solo-"+r.run, adminActing, "", http.StatusOK)["authenticators"].([]any)
	if len(soloList) != 2 {
		t.Fatalf("a solo member's credentials (password + legacy key) listed as %v", soloList)
	}

	dualList, _ := r.mustDo(t, http.MethodGet, "/api/v1/tenant/authenticators?username=dual-"+r.run, adminActing, "", http.StatusOK)["authenticators"].([]any)
	if len(dualList) != 1 || dualList[0].(map[string]any)["label"] != "minted in one" {
		t.Fatalf("a multi-tenant member's listing: %v", dualList)
	}

	graph := r.mustDo(t, http.MethodGet, "/api/v1/tenant/graph", adminActing, "", http.StatusOK)
	creds, _ := graph["authenticators"].([]any)
	if creds == nil {
		creds, _ = graph["credentials"].([]any)
	}

	got := labels(creds)
	for _, want := range []string{solo.ID + "/password/", solo.ID + "/api_key/legacy unstamped", dual.ID + "/api_key/minted in one"} {
		if !got[want] {
			t.Fatalf("the graph lacks %s: %v", want, got)
		}
	}

	if got[dual.ID+"/api_key/minted in two"] {
		t.Fatalf("the graph shows a credential minted in another tenant: %v", got)
	}
}
