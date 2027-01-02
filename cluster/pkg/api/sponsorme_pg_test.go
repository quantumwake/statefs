package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// TestSponsorMe is the member route for sponsor set to me.
// An agent or a service names the caller as sponsor. The sign-in rule
// is present only when the caller signed in through an identity provider.
// A person, another name, and the operator are refused. A seat with no
// sponsor field is unchanged.
func TestSponsorMe(t *testing.T) {
	r := newLastAdminRig(t)
	tn, admin := r.soleAdmin("spme")
	tok := r.adminToken(tn, admin)
	path := "/api/v1/tenant/members?tenant=" + tn.Slug

	t.Run("password session", func(t *testing.T) {
		member := r.seatSponsored(tok, path, "scout", "agent")
		if member["sponsor"] != admin.username || member["sponsor_signin"] != nil {
			t.Fatalf("password session: %v, want sponsor %s and no sign-in rule", member, admin.username)
		}
	})

	t.Run("identity provider session", func(t *testing.T) {
		member := r.seatSponsored(r.mintVia(tn, admin, auth.ViaIDToken), path, "idpbot", "service")
		if member["sponsor"] != admin.username || member["sponsor_signin"] != true {
			t.Fatalf("identity provider session: %v, want sponsor %s and the sign-in rule", member, admin.username)
		}
	})

	t.Run("sponsored credential session", func(t *testing.T) {
		member := r.seatSponsored(r.mintVia(tn, admin, auth.ViaSponsored), path, "keybot", "agent")
		if member["sponsor"] != admin.username || member["sponsor_signin"] != true {
			t.Fatalf("sponsored credential session: %v, want sponsor %s and the sign-in rule", member, admin.username)
		}
	})

	t.Run("is_admin", func(t *testing.T) {
		name := "boss-" + r.run
		r.wantSponsor(tok, path, fmt.Sprintf(`{"username":%q,"kind":"agent","is_admin":true,"sponsor":"me"}`, name),
			http.StatusBadRequest, "is_admin", "is_admin")
		var n int
		if err := r.db.QueryRow(`SELECT count(*) FROM statefs_identity WHERE username = $1`, name).Scan(&n); err != nil || n != 0 {
			t.Fatalf("is_admin left an identity: %d %v", n, err)
		}
	})

	t.Run("a name that exists", func(t *testing.T) {
		name := "taken-" + r.run
		if _, err := r.store.CreateIdentity(t.Context(), name, "agent", nil); err != nil {
			t.Fatal(err)
		}

		resp := call(t, r.ts, http.MethodPost, path, tok, fmt.Sprintf(`{"username":%q,"kind":"agent","sponsor":"me"}`, name))
		out := map[string]any{}
		decode(t, resp, &out)
		if resp.StatusCode != http.StatusConflict || out["code"] != "identity_exists" {
			t.Fatalf("a name that exists: %d %v", resp.StatusCode, out)
		}
	})

	t.Run("retired caller", func(t *testing.T) {
		caller := r.admin(tn, "leaver")
		r.admin(tn, "stand")
		retired := r.mintVia(tn, caller, "")
		if _, err := r.store.RetireMembership(t.Context(), tn.ID, caller.username); err != nil {
			t.Fatal(err)
		}

		name := "late-" + r.run
		r.wantSponsor(retired, path, fmt.Sprintf(`{"username":%q,"kind":"agent","sponsor":"me"}`, name),
			http.StatusForbidden, "seat_retired", "retired caller")
		var n int
		if err := r.db.QueryRow(`SELECT count(*) FROM statefs_identity WHERE username = $1`, name).Scan(&n); err != nil || n != 0 {
			t.Fatalf("a retired caller left an identity: %d %v", n, err)
		}
	})

	t.Run("is_admin is false", func(t *testing.T) {
		member := r.seatSponsored(tok, path, "clerk", "agent")
		if member["is_admin"] == true {
			t.Fatalf("answer is_admin: %v", member)
		}

		var admin bool
		err := r.db.QueryRow(`SELECT m.is_admin FROM statefs_membership m
			JOIN statefs_identity i ON i.id = m.identity_id
			WHERE i.username = $1 AND m.tenant_id = $2`, member["username"], tn.ID).Scan(&admin)
		if err != nil || admin {
			t.Fatalf("stored is_admin %v err %v", admin, err)
		}
	})

	t.Run("a sponsored administrator can be demoted", func(t *testing.T) {
		boss := r.admin(tn, "boss")
		agent, err := r.store.CreateIdentity(t.Context(), "oldadmin-"+r.run, "agent", nil)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := r.db.Exec(`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin, sponsor_id)
			VALUES ($1, $2, true, $3)`, agent.ID, tn.ID, boss.membershipID); err != nil {
			t.Fatal(err)
		}

		resp := call(t, r.ts, http.MethodPatch, "/api/v1/tenant/members/"+agent.Username+"?tenant="+tn.Slug, tok, `{"is_admin":false}`)
		out := map[string]any{}
		decode(t, resp, &out)
		if resp.StatusCode != http.StatusOK || out["is_admin"] == true {
			t.Fatalf("demote: %d %v", resp.StatusCode, out)
		}

		var admin bool
		if err := r.db.QueryRow(`SELECT is_admin FROM statefs_membership WHERE identity_id = $1 AND tenant_id = $2`, agent.ID, tn.ID).Scan(&admin); err != nil || admin {
			t.Fatalf("stored after demotion: %v %v", admin, err)
		}
	})

	t.Run("sponsored seat is not an administrator", func(t *testing.T) {
		member := r.seatSponsored(tok, path, "plainbot", "agent")
		name, _ := member["username"].(string)
		resp := call(t, r.ts, http.MethodPatch, "/api/v1/tenant/members/"+name+"?tenant="+tn.Slug, tok, `{"is_admin":true}`)
		out := map[string]any{}
		decode(t, resp, &out)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "sponsored seat") {
			t.Fatalf("patch is_admin: %d %v", resp.StatusCode, out)
		}
	})

	t.Run("the seat ends with the sponsor", func(t *testing.T) {
		sponsor := r.admin(tn, "lead")
		r.admin(tn, "other")
		member := r.seatSponsored(r.adminToken(tn, sponsor), path, "shadow", "agent")
		name, _ := member["username"].(string)
		if _, err := r.store.RetireMembership(t.Context(), tn.ID, sponsor.username); err != nil {
			t.Fatal(err)
		}

		var retired bool
		var createdBy string
		err := r.db.QueryRow(`SELECT m.retired_at IS NOT NULL, m.created_by::text
			FROM statefs_membership m JOIN statefs_identity i ON i.id = m.identity_id
			WHERE i.username = $1 AND m.tenant_id = $2`, name, tn.ID).Scan(&retired, &createdBy)
		if err != nil || !retired || createdBy != sponsor.identityID {
			t.Fatalf("seat after the sponsor leaves: retired %v created_by %s err %v", retired, createdBy, err)
		}
	})

	t.Run("no sponsor field", func(t *testing.T) {
		resp := call(t, r.ts, http.MethodPost, path, tok, fmt.Sprintf(`{"username":%q,"kind":"agent"}`, "plain-"+r.run))
		out := map[string]any{}
		decode(t, resp, &out)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("no sponsor field: %d %v", resp.StatusCode, out)
		}

		member, _ := out["member"].(map[string]any)
		if _, ok := member["sponsor"]; ok || member["sponsor_signin"] != nil {
			t.Fatalf("no sponsor field: %v", member)
		}
	})

	t.Run("a person", func(t *testing.T) {
		r.wantSponsor(tok, path, fmt.Sprintf(`{"username":%q,"kind":"person","sponsor":"me"}`, "eve-"+r.run),
			http.StatusBadRequest, "only an agent or a service", "a person")
	})

	t.Run("another name", func(t *testing.T) {
		r.wantSponsor(tok, path, fmt.Sprintf(`{"username":%q,"kind":"agent","sponsor":%q}`, "named-"+r.run, admin.username),
			http.StatusBadRequest, `sponsor must be "me"`, "another name")
	})

	t.Run("operator", func(t *testing.T) {
		resp := opCall(t, r.ts, http.MethodPost, path, fmt.Sprintf(`{"username":%q,"kind":"agent","sponsor":"me"}`, "op-"+r.run))
		out := map[string]any{}
		decode(t, resp, &out)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "no seat") {
			t.Fatalf("the operator: %d %v, want 400 and no seat", resp.StatusCode, out)
		}

		name := "op-" + r.run
		var n int
		if err := r.db.QueryRow(`SELECT count(*) FROM statefs_identity WHERE username = $1`, name).Scan(&n); err != nil || n != 0 {
			t.Fatalf("the operator left an identity: %d %v", n, err)
		}
	})

	t.Run("application", func(t *testing.T) {
		made, _, appTok := r.applicationTenant("spapp")
		name := "appbot-" + r.run
		r.wantSponsor(appTok, "/api/v1/tenant/members?tenant="+made.Slug,
			fmt.Sprintf(`{"username":%q,"kind":"agent","sponsor":"me"}`, name),
			http.StatusBadRequest, "no seat", "an application")
		var n int
		if err := r.db.QueryRow(`SELECT count(*) FROM statefs_identity WHERE username = $1`, name).Scan(&n); err != nil || n != 0 {
			t.Fatalf("an application left an identity: %d %v", n, err)
		}
	})
}

func (r *lastAdminRig) mintVia(tn postgres.Tenant, s lastAdminSeat, via string) string {
	r.t.Helper()
	tok, err := r.mint.Mint(auth.Identity{
		Username: s.username, IdentityID: s.identityID, Kind: "person",
		TenantSlug: tn.Slug, TenantID: tn.ID, MembershipID: s.membershipID,
		IsAdmin: true, Caps: []string{auth.CapRead, auth.CapWrite, auth.CapManage},
		Via: via,
	}.Claims(), time.Hour)
	if err != nil {
		r.t.Fatal(err)
	}

	return tok
}

func (r *lastAdminRig) seatSponsored(tok, path, name, kind string) map[string]any {
	r.t.Helper()
	body := fmt.Sprintf(`{"username":%q,"kind":%q,"password":"","is_admin":false,"sponsor":"me"}`, name+"-"+r.run, kind)
	resp := call(r.t, r.ts, http.MethodPost, path, tok, body)
	out := map[string]any{}
	decode(r.t, resp, &out)
	if resp.StatusCode != http.StatusOK {
		r.t.Fatalf("seat %s: %d %v", name, resp.StatusCode, out)
	}

	member, _ := out["member"].(map[string]any)
	if out["username"] != name+"-"+r.run || member["kind"] != kind {
		r.t.Fatalf("seat %s: %v", name, out)
	}

	return member
}

func (r *lastAdminRig) wantSponsor(tok, path, body string, status int, text, who string) {
	r.t.Helper()
	resp := call(r.t, r.ts, http.MethodPost, path, tok, body)
	out := map[string]any{}
	decode(r.t, resp, &out)
	got := fmt.Sprint(out["code"]) + " " + fmt.Sprint(out["error"])
	if resp.StatusCode != status || !strings.Contains(got, text) {
		r.t.Fatalf("%s: %d %v, want %d and %q", who, resp.StatusCode, out, status, text)
	}
}
