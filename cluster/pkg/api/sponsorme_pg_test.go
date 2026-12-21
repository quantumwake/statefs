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
		if member["sponsor"] != admin.username || member["sponsor_signin"] != nil {
			t.Fatalf("sponsored credential session: %v, want sponsor %s and no sign-in rule", member, admin.username)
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
	})

	t.Run("application", func(t *testing.T) {
		made, _, appTok := r.applicationTenant("spapp")
		r.wantSponsor(appTok, "/api/v1/tenant/members?tenant="+made.Slug,
			fmt.Sprintf(`{"username":%q,"kind":"agent","sponsor":"me"}`, "appbot-"+r.run),
			http.StatusForbidden, "no live seat", "an application")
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
	if resp.StatusCode != status || !strings.Contains(fmt.Sprint(out["error"]), text) {
		r.t.Fatalf("%s: %d %v, want %d and %q", who, resp.StatusCode, out, status, text)
	}
}
