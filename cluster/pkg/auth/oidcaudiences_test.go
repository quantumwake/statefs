package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// More than one audience per issuer: aud must hold at least one
// registered audience, and a multi-valued aud with an azp needs azp
// registered too.

func TestOIDCAcceptsAnyRegisteredAudience(t *testing.T) {
	r := newOIDCRig(t, func(c *OIDCIssuer) { c.Audience, c.Audiences = "", []string{"statefs", "parley"} })
	tok := func(claims map[string]any) string {
		t.Helper()
		claims["sub"], claims["firm"] = "alice", "demo"
		raw, err := r.idp.Token(localdevidp.Spec{Claims: claims})
		if err != nil {
			t.Fatal(err)
		}

		return raw
	}

	accepted := map[string]map[string]any{
		"the second registered audience alone":                {"aud": "parley"},
		"an array holding one registered audience":            {"aud": []string{"other", "statefs"}},
		"several audiences, azp registered":                   {"aud": []string{"parley", "statefs"}, "azp": "parley"},
		"several audiences, no azp":                           {"aud": []string{"parley", "other"}},
		"one audience, azp unregistered (not checked)":        {"aud": "statefs", "azp": "other"},
		"a one-element array, azp unregistered (not checked)": {"aud": []string{"statefs"}, "azp": "other"},
	}
	for name, claims := range accepted {
		t.Run("accept/"+name, func(t *testing.T) { r.mustAccept(tok(claims)) })
	}

	refused := map[string]struct {
		claims map[string]any
		reason string
	}{
		"an unregistered audience":            {map[string]any{"aud": "other"}, "audience mismatch"},
		"an array of unregistered audiences":  {map[string]any{"aud": []string{"other", "more"}}, "audience mismatch"},
		"several audiences, azp unregistered": {map[string]any{"aud": []string{"other", "statefs"}, "azp": "other"}, "azp"},
		"several audiences, azp not a string": {map[string]any{"aud": []string{"parley", "statefs"}, "azp": 7}, "azp"},
		"several audiences, azp empty":        {map[string]any{"aud": []string{"parley", "statefs"}, "azp": ""}, "azp"},
		"an array holding a non-string":       {map[string]any{"aud": []any{"statefs", 3}}, "audience mismatch"},
		"an empty array":                      {map[string]any{"aud": []string{}}, "audience mismatch"},
		"an empty string":                     {map[string]any{"aud": ""}, "audience mismatch"},
		"an object":                           {map[string]any{"aud": map[string]any{"statefs": true}}, "audience mismatch"},
	}
	for name, c := range refused {
		t.Run("refuse/"+name, func(t *testing.T) { r.mustRefuse(tok(c.claims), c.reason) })
	}
}

// The shorthand still means exactly one audience: a token for another
// client is refused, and so is a multi-audience token whose azp is that
// other client.
func TestOIDCAudienceShorthandIsOneAudience(t *testing.T) {
	r := newOIDCRig(t, nil) // audience: statefs
	cli, _ := r.idp.Token(localdevidp.Spec{Claims: map[string]any{"sub": "a", "firm": "demo", "aud": []string{"parley", "statefs"}, "azp": "parley"}})
	r.mustRefuse(cli, "azp")
	other, _ := r.idp.Token(localdevidp.Spec{Claims: map[string]any{"sub": "a", "firm": "demo", "aud": "parley"}})
	r.mustRefuse(other, "audience mismatch")
}

// The file form: audiences parses, both forms in one issuer are refused,
// sponsor_max_idle defaults to 7 days, and the sponsored-credential caps
// default to 90 and 365 days and follow the file.
func TestOIDCConfigAudiencesAndSponsorIdle(t *testing.T) {
	both := `{"issuers":[{"issuer":"https://i.example","audience":"a","audiences":["b"],"tenants":["demo"],
		"tenant":{"claim":"firm"},"seat":{"claim":"sub"}}]}`
	cfgs, err := ParseOIDCConfig([]byte(both))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := NewOIDC(cfgs); err == nil || !strings.Contains(err.Error(), "exclusive") {
		t.Fatalf("audience and audiences together: %v", err)
	}

	list := `{"issuers":[{"issuer":"https://i.example","audiences":["statefs","parley"],"tenants":["demo"],
		"tenant":{"claim":"firm"},"seat":{"claim":"sub"}},
		{"issuer":"https://j.example","audience":"statefs","sponsor_max_idle":"48h","tenants":["demo"],
		"sponsored_api_key_max_age":"240h","sponsored_public_key_max_age":"720h",
		"tenant":{"claim":"firm"},"seat":{"claim":"sub"}}]}`
	if cfgs, err = ParseOIDCConfig([]byte(list)); err != nil {
		t.Fatal(err)
	}

	o, err := NewOIDC(cfgs)
	if err != nil {
		t.Fatal(err)
	}

	if got := o.Issuers()[0].RegisteredAudiences(); strings.Join(got, ",") != "parley,statefs" {
		t.Fatalf("registered audiences %v", got)
	}

	if a, ok := o.SponsoredKeyMaxAges("https://i.example"); !ok || a.APIKey != 90*24*time.Hour || a.PublicKey != 365*24*time.Hour {
		t.Fatalf("default sponsored key caps %v %v", a, ok)
	}

	if a, ok := o.SponsoredKeyMaxAges("https://j.example"); !ok || a.APIKey != 240*time.Hour || a.PublicKey != 720*time.Hour {
		t.Fatalf("configured sponsored key caps %v %v", a, ok)
	}

	if d, ok := o.SponsorMaxIdle("https://i.example"); !ok || d != 7*24*time.Hour {
		t.Fatalf("default sponsor_max_idle %v %v", d, ok)
	}

	if d, ok := o.SponsorMaxIdle("https://j.example"); !ok || d != 48*time.Hour {
		t.Fatalf("sponsor_max_idle 48h answered %v %v", d, ok)
	}

	if _, ok := o.SponsorMaxIdle("https://gone.example"); ok {
		t.Fatal("an untrusted issuer must answer no window at all")
	}
}
