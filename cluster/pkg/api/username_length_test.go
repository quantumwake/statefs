package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// name answers a username of n characters: a letter, then digits.
func name(n int) string { return "u" + strings.Repeat("7", n-1) }

// A username may be up to 192 characters. A tenant slug stays at 63.
func TestUsernameUpTo192Characters(t *testing.T) {
	ts, _, _ := identityHarness(t)

	cases := []struct {
		slug, admin string
		want        int
	}{
		{"acme", name(192), http.StatusOK},
		{"wide", name(193), http.StatusBadRequest},
		{strings.Repeat("s", 63), "bob", http.StatusOK},
		{strings.Repeat("s", 64), "carol", http.StatusBadRequest},
	}
	for _, c := range cases {
		resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
			`{"slug":"`+c.slug+`","admin":{"username":"`+c.admin+`","password":"s3cret"}}`)
		if resp.StatusCode != c.want {
			t.Fatalf("tenant %d chars, admin %d chars: %d, want %d", len(c.slug), len(c.admin), resp.StatusCode, c.want)
		}
	}

	admin, _ := exchange(t, ts, `{"username":"`+name(192)+`","password":"s3cret"}`, http.StatusOK)
	for n, want := range map[int]int{64: http.StatusOK, 192: http.StatusOK, 193: http.StatusBadRequest} {
		member := "m" + strings.Repeat("8", n-1)
		resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"`+member+`","kind":"service"}`)
		if resp.StatusCode != want {
			t.Fatalf("member of %d chars: %d, want %d", n, resp.StatusCode, want)
		}
	}
}

// In an organization that an account made, the directory puts the slug in
// front of the name. The Slack gateway's member then has the longest name
// that statefs.io makes today: <slug>.slack-gateway-<slug>, 141 characters
// for a slug of 63.
func TestAccountOrganizationTakesTheGatewayName(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	owner := r.person(t, "owner")
	slug := ("org-" + r.run + strings.Repeat("x", 63))[:63]
	r.createTenant(t, owner, slug)
	acting, _ := r.acting(t, owner, slug)

	gateway := "slack-gateway-" + slug
	out := r.mustDo(t, http.MethodPost, "/api/v1/tenant/members", acting, `{"username":"`+gateway+`","kind":"service"}`, http.StatusOK)
	want := slug + "." + gateway
	if len(want) != 141 || out["username"] != want || out["prefixed"] != true {
		t.Fatalf("answer %v, want the member %q", out, want)
	}

	// The slug, a dot and 128 characters: 192, the most.
	r.mustDo(t, http.MethodPost, "/api/v1/tenant/members", acting, `{"username":"`+name(128)+`","kind":"service"}`, http.StatusOK)
	got, body := r.do(t, http.MethodPost, "/api/v1/tenant/members", acting, `{"username":"`+name(129)+`","kind":"service"}`)
	if msg, _ := body["error"].(string); got != http.StatusBadRequest || !strings.Contains(msg, "192") {
		t.Fatalf("129 behind the slug: %d %v, want 400 naming 192", got, body)
	}
}
