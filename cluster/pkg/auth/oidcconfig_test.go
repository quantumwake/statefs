package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// ── the file: fail closed ───────────────────────────────────────────────

func TestOIDCConfigFileFailsClosed(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		return p
	}

	good := `{"issuers":[{"issuer":"https://i.example","audience":"statefs","tenants":["demo"],
		"tenant":{"claim":"scope","prefix":"statefs:tenant:"},"seat":{"claim":"sub"}}]}`
	if _, err := NewOIDCFromFile(write("good.json", good)); err != nil {
		t.Fatalf("a good file refused: %v", err)
	}

	cases := map[string]struct{ body, reason string }{
		"unknown field":        {`{"issuers":[],"extra_field":1}`, "unknown field"},
		"unknown nested field": {strings.Replace(good, `"claim":"sub"`, `"claim":"sub","prefx":"x"`, 1), "unknown field"},
		"trailing data":        {good + ` {"issuers":[]}`, "trailing data"},
		"null":                 {`null`, "null"},
		"no issuers":           {`{"issuers":[]}`, "no issuers"},
		"empty":                {``, "EOF"},
		"not json":             {`issuers: []`, "invalid character"},
		"array":                {`[` + good + `]`, "cannot unmarshal array"},
	}
	for name, c := range cases {
		_, err := NewOIDCFromFile(write(strings.ReplaceAll(name, " ", "-")+".json", c.body))
		if err == nil || !strings.Contains(err.Error(), c.reason) {
			t.Fatalf("%s: err = %v, want it to say %q", name, err, c.reason)
		}
	}

	if _, err := NewOIDCFromFile(filepath.Join(dir, "absent.json")); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("an unreadable file: %v", err)
	}
}

func TestOIDCConfigRefusesEveryInvalidRule(t *testing.T) {
	rule := func(claim string) *OIDCRule { return &OIDCRule{Claim: claim} }
	base := func() OIDCIssuer {
		return OIDCIssuer{Issuer: "https://i.example", Audience: "a", Tenants: []string{"demo", "acme"},
			Tenant: rule("firm"), Seat: rule("sub")}
	}
	cases := map[string]struct {
		tweak  func(*OIDCIssuer)
		reason string
	}{
		"no issuer":             {func(c *OIDCIssuer) { c.Issuer = "" }, "issuer is required"},
		"no audience":           {func(c *OIDCIssuer) { c.Audience = "" }, "audience (or audiences) is required"},
		"empty audiences":       {func(c *OIDCIssuer) { c.Audience, c.Audiences = "", []string{} }, "audience (or audiences) is required"},
		"both audience forms":   {func(c *OIDCIssuer) { c.Audiences = []string{"b"} }, "audience and audiences are exclusive"},
		"empty audience entry":  {func(c *OIDCIssuer) { c.Audience, c.Audiences = "", []string{"a", ""} }, "non-empty"},
		"repeated audience":     {func(c *OIDCIssuer) { c.Audience, c.Audiences = "", []string{"a", "a"} }, "listed twice"},
		"bad sponsor_max_idle":  {func(c *OIDCIssuer) { c.SponsorMaxIdle = "a month" }, "sponsor_max_idle"},
		"zero sponsor idle":     {func(c *OIDCIssuer) { c.SponsorMaxIdle = "0s" }, "sponsor_max_idle"},
		"sponsor idle > 1y":     {func(c *OIDCIssuer) { c.SponsorMaxIdle = "9000h" }, "sponsor_max_idle"},
		"api key cap > 366d":    {func(c *OIDCIssuer) { c.SponsoredAPIKeyMaxAge = "9000h" }, "sponsored_api_key_max_age"},
		"public key cap zero":   {func(c *OIDCIssuer) { c.SponsoredPublicKeyMaxAge = "0s" }, "sponsored_public_key_max_age"},
		"bad leeway":            {func(c *OIDCIssuer) { c.Leeway = "soon" }, "leeway"},
		"negative leeway":       {func(c *OIDCIssuer) { c.Leeway = "-1s" }, "leeway"},
		"bad max_age":           {func(c *OIDCIssuer) { c.MaxAge = "0s" }, "max_age"},
		"empty typ":             {func(c *OIDCIssuer) { c.Typ = []string{} }, "typ"},
		"no tenants":            {func(c *OIDCIssuer) { c.Tenants = nil }, "tenants is required"},
		"_cluster listed":       {func(c *OIDCIssuer) { c.Tenants = []string{"demo", ClusterTenantSlug} }, "may never list _cluster"},
		"tenant not a slug":     {func(c *OIDCIssuer) { c.Tenants = []string{"Demo Corp"} }, "is not a slug"},
		"tenant repeated":       {func(c *OIDCIssuer) { c.Tenants = []string{"demo", "demo"} }, "repeated"},
		"no tenant rule":        {func(c *OIDCIssuer) { c.Tenant = nil }, "tenants needs a tenant rule"},
		"no tenant rule, email": {func(c *OIDCIssuer) { c.Tenant, c.Tenants, c.Seat = nil, nil, rule("email") }, "issues accounts only"},
		"no seat rule":          {func(c *OIDCIssuer) { c.Seat = nil }, "a tenant rule and a seat rule are required"},
		"scopes and tenant":     {func(c *OIDCIssuer) { c.Scopes = &OIDCRule{Claim: "scope", Pattern: "s:{tenant}:{seat}"} }, "scopes replaces the tenant and seat rules"},
		"empty claim":           {func(c *OIDCIssuer) { c.Seat = rule(" ") }, "seat rule: claim is required"},
		"prefix and pattern":    {func(c *OIDCIssuer) { c.Tenant = &OIDCRule{Claim: "scope", Prefix: "p:", Pattern: "p:{tenant}"} }, "exclusive"},
		"adjacent fields":       {func(c *OIDCIssuer) { c.Caps = &OIDCRule{Claim: "scope", Pattern: "s:{tenant}{cap}"} }, "literal text between them"},
		"unknown field":         {func(c *OIDCIssuer) { c.Tenant = &OIDCRule{Claim: "scope", Pattern: "s:{org}"} }, "field {org} is unknown"},
		"seat field in tenant":  {func(c *OIDCIssuer) { c.Tenant = &OIDCRule{Claim: "scope", Pattern: "s:{tenant}:{seat}"} }, "field {seat} is unknown"},
		"repeated field":        {func(c *OIDCIssuer) { c.Tenant = &OIDCRule{Claim: "scope", Pattern: "{tenant}:{tenant}"} }, "repeated"},
		"field missing":         {func(c *OIDCIssuer) { c.Caps = &OIDCRule{Claim: "scope", Pattern: "s:{tenant}:cap"} }, "field {cap} is required"},
		"unclosed brace":        {func(c *OIDCIssuer) { c.Tenant = &OIDCRule{Claim: "scope", Pattern: "s:{tenant"} }, "unclosed"},
		"stray brace":           {func(c *OIDCIssuer) { c.Tenant = &OIDCRule{Claim: "scope", Pattern: "s:}{tenant}"} }, "unmatched"},
		"manage as default":     {func(c *OIDCIssuer) { c.Caps = &OIDCRule{Claim: "groups", Default: []string{"read", "manage"}} }, "manage only from the claim itself"},
		"empty default":         {func(c *OIDCIssuer) { c.Caps = &OIDCRule{Claim: "groups", Default: []string{}} }, "an empty default"},
		"unknown default":       {func(c *OIDCIssuer) { c.Caps = &OIDCRule{Claim: "groups", Default: []string{"admin"}} }, "default"},
		"default on tenant":     {func(c *OIDCIssuer) { c.Tenant = &OIDCRule{Claim: "firm", Default: []string{"demo"}} }, "only the caps rule takes a default"},
		"map off allowlist":     {func(c *OIDCIssuer) { c.Tenant = &OIDCRule{Claim: "firm", Map: map[string]string{"1": "beta"}} }, "names a tenant not in tenants"},
		"map to _cluster": {func(c *OIDCIssuer) {
			c.Tenant = &OIDCRule{Claim: "firm", Map: map[string]string{"1": ClusterTenantSlug}}
		}, "names a tenant not in tenants"},
		"caps map unknown": {func(c *OIDCIssuer) { c.Caps = &OIDCRule{Claim: "groups", Map: map[string]string{"g": "root"}} }, "is not read, write, own or manage"},
		"empty map":        {func(c *OIDCIssuer) { c.Seat = &OIDCRule{Claim: "sub", Map: map[string]string{}} }, "empty map"},
		"extra reserved":   {func(c *OIDCIssuer) { c.Extra = []string{"seat"} }, "reserved"},
		"extra repeated":   {func(c *OIDCIssuer) { c.Extra = []string{"a", "a"} }, "repeated"},
		"too many extras":  {func(c *OIDCIssuer) { c.Extra = []string{"a", "b", "c", "d", "e", "f", "g"} }, "at most 6"},
	}
	for name, c := range cases {
		cfg := base()
		c.tweak(&cfg)
		_, err := NewOIDC([]OIDCIssuer{cfg})
		if err == nil || !strings.Contains(err.Error(), c.reason) {
			t.Fatalf("%s: err = %v, want it to say %q", name, err, c.reason)
		}
	}

	scopesOnly := func(scopes *OIDCRule) OIDCIssuer {
		c := base()
		c.Tenant, c.Seat, c.Scopes = nil, nil, scopes
		return c
	}
	for name, c := range map[string]struct {
		cfg    OIDCIssuer
		reason string
	}{
		"scopes without seat":  {scopesOnly(&OIDCRule{Claim: "scope", Pattern: "s:{tenant}:active"}), "field {seat} is required"},
		"scopes with a prefix": {scopesOnly(&OIDCRule{Claim: "scope", Prefix: "s:"}), "takes a pattern, not a prefix"},
		"scopes with a map":    {scopesOnly(&OIDCRule{Claim: "scope", Pattern: "s:{tenant}:{seat}", Map: map[string]string{"a": "b"}}), "map is not supported"},
		"scopes with {cap}":    {scopesOnly(&OIDCRule{Claim: "scope", Pattern: "s:{tenant}:{seat}:{cap}"}), "field {cap} is unknown"},
	} {
		if _, err := NewOIDC([]OIDCIssuer{c.cfg}); err == nil || !strings.Contains(err.Error(), c.reason) {
			t.Fatalf("%s: err = %v, want %q", name, err, c.reason)
		}
	}

	dup := base()
	if _, err := NewOIDC([]OIDCIssuer{dup, dup}); err == nil || !strings.Contains(err.Error(), "configured twice") {
		t.Fatalf("duplicate issuer: %v", err)
	}
}

// The two example files the repository ships parse and validate.
func TestOIDCShippedExampleConfigsAreValid(t *testing.T) {
	for _, name := range []string{"localdev-idp.json", "localdev-idp-scoped.json", "localdev-idp-open.json"} {
		if _, err := NewOIDCFromFile(filepath.Join("..", "..", "..", "deploy", "oidc", name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// ── the mapping ─────────────────────────────────────────────────────────

// mapWith builds an issuer from cfg and maps one payload.
func mapWith(t *testing.T, cfg OIDCIssuer, payload map[string]any) ([]OIDCSeat, error) {
	t.Helper()
	cfg.Issuer, cfg.Audience = "https://i.example", "statefs"
	iss, err := buildOIDCIssuer(cfg)
	if err != nil {
		t.Fatalf("config: %v", err)
	}

	seats, _, err := iss.mapClaims(payload)
	return seats, err
}

func seatsString(seats []OIDCSeat) string {
	parts := make([]string, 0, len(seats))
	for _, s := range seats {
		parts = append(parts, s.Tenant+"/"+s.Seat+"/"+strings.Join(s.Caps, "+"))
	}

	return strings.Join(parts, " ")
}

func TestOIDCMappingScopeAndScpWithAPrefix(t *testing.T) {
	cfg := OIDCIssuer{Tenants: []string{"demo", "acme"},
		Tenant: &OIDCRule{Claim: "scope", Prefix: "statefs:tenant:"}, Seat: &OIDCRule{Claim: "sub"}}
	seats, err := mapWith(t, cfg, map[string]any{"sub": "alice", "scope": "openid statefs:tenant:demo profile statefs:tenant:acme"})
	if err != nil || seatsString(seats) != "acme/alice/read+write+own demo/alice/read+write+own" {
		t.Fatalf("scope string: %s %v", seatsString(seats), err)
	}

	cfg.Tenant.Claim = "scp"
	seats, err = mapWith(t, cfg, map[string]any{"sub": "alice", "scp": []any{"openid", "statefs:tenant:demo"}})
	if err != nil || seatsString(seats) != "demo/alice/read+write+own" {
		t.Fatalf("scp array: %s %v", seatsString(seats), err)
	}

	// A tenant not on the allowlist is dropped; none left refuses.
	_, err = mapWith(t, cfg, map[string]any{"sub": "alice", "scp": []any{"statefs:tenant:beta"}})
	if err == nil || !strings.Contains(err.Error(), "no allowed tenant (produced beta; tenants allows acme, demo)") {
		t.Fatalf("off the allowlist: %v", err)
	}

	// _cluster is never produced, whatever the claim says.
	_, err = mapWith(t, cfg, map[string]any{"sub": "alice", "scp": []any{"statefs:tenant:_cluster"}})
	if err == nil || !strings.Contains(err.Error(), "no allowed tenant") {
		t.Fatalf("_cluster: %v", err)
	}
}

func TestOIDCMappingMapTranslatesAndDrops(t *testing.T) {
	cfg := OIDCIssuer{Tenants: []string{"acme"},
		Tenant: &OIDCRule{Claim: "firm_id", Map: map[string]string{"8741": "acme"}}, Seat: &OIDCRule{Claim: "employeeid"}}
	seats, err := mapWith(t, cfg, map[string]any{"firm_id": "8741", "employeeid": "e-1001"})
	if err != nil || seatsString(seats) != "acme/e-1001/read+write+own" {
		t.Fatalf("mapped: %s %v", seatsString(seats), err)
	}

	if _, err := mapWith(t, cfg, map[string]any{"firm_id": "9999", "employeeid": "e-1001"}); err == nil || !strings.Contains(err.Error(), "no allowed tenant") {
		t.Fatalf("an unmapped value must be dropped: %v", err)
	}

	// Numbers stay refused, also where a map would know them.
	if _, err := mapWith(t, cfg, map[string]any{"firm_id": 8741.0, "employeeid": "e-1001"}); err == nil || !strings.Contains(err.Error(), "not a string") {
		t.Fatalf("a number: %v", err)
	}
}

func TestOIDCMappingDottedPathAndNamespacedClaims(t *testing.T) {
	cfg := OIDCIssuer{Tenants: []string{"demo"},
		Tenant: &OIDCRule{Claim: "https://statefs.example/tenant"}, Seat: &OIDCRule{Claim: "ext.employee.id"}}
	seats, err := mapWith(t, cfg, map[string]any{"https://statefs.example/tenant": "demo",
		"ext": map[string]any{"employee": map[string]any{"id": "e7"}}})
	if err != nil || seatsString(seats) != "demo/e7/read+write+own" {
		t.Fatalf("%s %v", seatsString(seats), err)
	}
}

func TestOIDCMappingSeatMustBeExactlyOne(t *testing.T) {
	cfg := OIDCIssuer{Tenants: []string{"demo"}, Tenant: &OIDCRule{Claim: "firm"},
		Seat: &OIDCRule{Claim: "scope", Prefix: "seat:"}}
	if seats, err := mapWith(t, cfg, map[string]any{"firm": "demo", "scope": "openid seat:u1"}); err != nil || seats[0].Seat != "u1" {
		t.Fatalf("one: %+v %v", seats, err)
	}

	if _, err := mapWith(t, cfg, map[string]any{"firm": "demo", "scope": "seat:u1 seat:u2"}); err == nil || !strings.Contains(err.Error(), "produced 2 values") {
		t.Fatalf("two: %v", err)
	}

	if _, err := mapWith(t, cfg, map[string]any{"firm": "demo", "scope": "openid"}); err == nil || !strings.Contains(err.Error(), "produced 0 values") {
		t.Fatalf("none: %v", err)
	}

	cfg.Seat = &OIDCRule{Claim: "groups"}
	if _, err := mapWith(t, cfg, map[string]any{"firm": "demo", "groups": []any{"u1"}}); err == nil || !strings.Contains(err.Error(), "needs a prefix or a pattern") {
		t.Fatalf("a list without a prefix: %v", err)
	}
}

func TestOIDCMappingCaps(t *testing.T) {
	cfg := OIDCIssuer{Tenants: []string{"demo"}, Tenant: &OIDCRule{Claim: "firm"}, Seat: &OIDCRule{Claim: "sub"},
		Caps: &OIDCRule{Claim: "groups", Prefix: "statefs-", Default: []string{"read"}}}
	p := func(groups ...any) map[string]any {
		out := map[string]any{"firm": "demo", "sub": "alice"}
		if groups != nil {
			out["groups"] = groups
		}

		return out
	}

	cases := []struct {
		payload  map[string]any
		want     string
		fromRule bool
	}{
		{p("statefs-write", "statefs-read", "engineering"), "demo/alice/read+write", true},
		{p("statefs-manage"), "demo/alice/manage", true},                        // manage only from the claim itself
		{p("statefs-root", "statefs-admin", "other"), "demo/alice/read", false}, // unknown dropped -> the default
		{p(), "demo/alice/read", false},                                         // absent -> the default
	}
	for _, c := range cases {
		seats, err := mapWith(t, cfg, c.payload)
		if err != nil || seatsString(seats) != c.want || seats[0].CapsFromRule != c.fromRule {
			t.Fatalf("%v: %s (from rule %v) %v, want %s", c.payload, seatsString(seats), seats[0].CapsFromRule, err, c.want)
		}
	}

	// With no caps rule at all: read, write, own — never manage.
	cfg.Caps = nil
	seats, _ := mapWith(t, cfg, p("statefs-manage"))
	if seatsString(seats) != "demo/alice/read+write+own" || seats[0].CapsFromRule {
		t.Fatalf("no caps rule: %s", seatsString(seats))
	}

	// A caps map may name manage explicitly.
	cfg.Caps = &OIDCRule{Claim: "role", Map: map[string]string{"owner": "manage", "member": "write"}}
	seats, _ = mapWith(t, cfg, map[string]any{"firm": "demo", "sub": "alice", "role": "owner"})
	if seatsString(seats) != "demo/alice/manage" || !seats[0].CapsFromRule {
		t.Fatalf("mapped manage: %s", seatsString(seats))
	}
}

// ── the scopes pattern (the owner's statefs:{tenant}:{seat}:active) ─────

func scopedIssuer() OIDCIssuer {
	return OIDCIssuer{Tenants: []string{"demo", "acme", "beta"},
		Scopes: &OIDCRule{Claim: "scope", Pattern: "statefs:{tenant}:{seat}:active"},
		Caps:   &OIDCRule{Claim: "scope", Pattern: "statefs:{tenant}:cap:{cap}"}}
}

func TestOIDCScopesSeveralTenantsInOneToken(t *testing.T) {
	scope := "openid statefs:demo:9f1c2a7e-0b1d-4c55-a1aa-2f9d6a1c0e33:active statefs:acme:u-17:active"
	seats, err := mapWith(t, scopedIssuer(), map[string]any{"scope": scope})
	if err != nil || seatsString(seats) != "acme/u-17/read+write+own demo/9f1c2a7e-0b1d-4c55-a1aa-2f9d6a1c0e33/read+write+own" {
		t.Fatalf("%s %v", seatsString(seats), err)
	}
}

// The provider activates a seat by issuing its ":active" scope: a tenant
// whose item is missing, or says anything but active, has no seat here.
func TestOIDCScopesWithoutActiveHaveNoSeat(t *testing.T) {
	seats, err := mapWith(t, scopedIssuer(), map[string]any{"scope": "statefs:demo:alice:active statefs:acme:alice:suspended statefs:beta:alice"})
	if err != nil || seatsString(seats) != "demo/alice/read+write+own" {
		t.Fatalf("%s %v", seatsString(seats), err)
	}

	_, err = mapWith(t, scopedIssuer(), map[string]any{"scope": "statefs:acme:alice:suspended"})
	if err == nil || !strings.Contains(err.Error(), "no item yields an allowed tenant and its seat") {
		t.Fatalf("no active item: %v", err)
	}
}

func TestOIDCScopesLiteralTextMustMatchExactly(t *testing.T) {
	for _, item := range []string{
		"statefs:demo:alice:activ",   // short literal
		"statefs:demo:alice:active2", // longer literal
		"statefx:demo:alice:active",  // wrong prefix literal
		"xstatefs:demo:alice:active", // anchored at the start
		"statefs:demo:a:b:active",    // a field never holds ':'
		"statefs::alice:active",      // a field holds at least one character
		"STATEFS:demo:alice:active",  // literals are case sensitive
	} {
		if _, err := mapWith(t, scopedIssuer(), map[string]any{"scope": item}); err == nil {
			t.Fatalf("%q matched the pattern", item)
		}
	}
}

func TestOIDCScopesCapsAreScopedToTheirOwnTenant(t *testing.T) {
	scope := "statefs:demo:alice:active statefs:acme:alice:active statefs:demo:cap:manage statefs:acme:cap:read statefs:beta:cap:write"
	seats, err := mapWith(t, scopedIssuer(), map[string]any{"scope": scope})
	if err != nil || seatsString(seats) != "acme/alice/read demo/alice/manage" {
		t.Fatalf("%s %v", seatsString(seats), err)
	}

	if !seats[0].CapsFromRule || !seats[1].CapsFromRule {
		t.Fatalf("both from the rule: %+v", seats)
	}

	// A cap for a tenant with no active seat grants nothing anywhere, and a
	// tenant with no cap item gets the default.
	seats, _ = mapWith(t, scopedIssuer(), map[string]any{"scope": "statefs:demo:alice:active statefs:acme:cap:manage"})
	if seatsString(seats) != "demo/alice/read+write+own" || seats[0].CapsFromRule {
		t.Fatalf("a foreign cap leaked: %s", seatsString(seats))
	}
}

// The second review's repro: with a tenant map, a {tenant} caps item
// spelled the IdP's way must reach the mapped slug's seat.
func TestOIDCCapsPatternFollowsTheTenantMap(t *testing.T) {
	cfg := OIDCIssuer{Tenants: []string{"acme", "beta"},
		Tenant: &OIDCRule{Claim: "org", Map: map[string]string{"org-1": "acme", "org-2": "beta"}},
		Seat:   &OIDCRule{Claim: "sub"},
		Caps:   &OIDCRule{Claim: "scope", Pattern: "statefs:{tenant}:cap:{cap}"}}
	seats, err := mapWith(t, cfg, map[string]any{"org": "org-1", "sub": "alice", "scope": "statefs:org-1:cap:read"})
	if err != nil || seatsString(seats) != "acme/alice/read" || !seats[0].CapsFromRule {
		t.Fatalf("%s %v", seatsString(seats), err)
	}

	// A cap for another (mapped) tenant, an unmapped spelling, and the slug
	// itself (which the map does not know) grant nothing here.
	seats, _ = mapWith(t, cfg, map[string]any{"org": "org-1", "sub": "alice",
		"scope": "statefs:org-2:cap:manage statefs:org-9:cap:manage statefs:acme:cap:manage"})
	if seatsString(seats) != "acme/alice/read+write+own" || seats[0].CapsFromRule {
		t.Fatalf("a foreign cap leaked: %s", seatsString(seats))
	}
}

func TestOIDCScopesRefuseTwoSeatsForOneTenant(t *testing.T) {
	_, err := mapWith(t, scopedIssuer(), map[string]any{"scope": "statefs:demo:alice:active statefs:demo:bob:active"})
	if err == nil || !strings.Contains(err.Error(), `tenant "demo" has two seats`) {
		t.Fatalf("%v", err)
	}
}

func TestOIDCScopesAllowlistAndClusterStillApply(t *testing.T) {
	_, err := mapWith(t, scopedIssuer(), map[string]any{"scope": "statefs:_cluster:alice:active statefs:gamma:alice:active"})
	if err == nil || !strings.Contains(err.Error(), "produced _cluster, gamma") {
		t.Fatalf("%v", err)
	}
}

// ── keys: kid-less tokens and rotation (findings 4 and 11) ──────────────

func TestOIDCKidlessTokenAgainstASingleKeyJWKS(t *testing.T) {
	r := newOIDCRig(t, nil)
	claims := map[string]any{"sub": "alice", "firm": "demo"}
	kidless := mustTok(r.idp.Token(localdevidp.Spec{Claims: claims, NoKid: true}))
	r.mustAccept(kidless)

	// Signed by another key, still without a kid: refused, and the one
	// rate-limited refetch it may cost is spent inside the window.
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	r.mustRefuse(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims, NoKid: true, Key: other})), "signature does not verify (refetch is rate limited)")
}

// Finding 4: the provider rotates its only key; a kid-less token signed
// by the new key fails against the cached one, which costs one refresh
// (rate limited) and one retry — so it recovers without a restart.
func TestOIDCKidlessTokenSurvivesKeyRotation(t *testing.T) {
	r := newOIDCRig(t, nil)
	claims := map[string]any{"sub": "alice", "firm": "demo"}
	r.mustAccept(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims, NoKid: true})))
	if got := r.jwksHit.Load(); got != 1 {
		t.Fatalf("fetches = %d", got)
	}

	r.cur.Store(r.newIdP())
	rotated := mustTok(r.cur.Load().Token(localdevidp.Spec{Claims: claims, NoKid: true}))
	r.mustRefuse(rotated, "signature does not verify (refetch is rate limited)")
	if got := r.jwksHit.Load(); got != 1 {
		t.Fatalf("refetched inside the window: %d", got)
	}

	r.now.Add(31)
	rotated = mustTok(r.cur.Load().Token(localdevidp.Spec{Claims: claims, NoKid: true}))
	r.mustAccept(rotated)
	if got := r.jwksHit.Load(); got != 2 {
		t.Fatalf("want exactly one refetch, got %d total", got)
	}
}

// The same holds for a key replaced under an unchanged kid.
func TestOIDCSameKidRotationRefreshesOnce(t *testing.T) {
	old, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	fresh, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	var served atomic.Pointer[ecdsa.PrivateKey]
	var hits atomic.Int64
	served.Store(old)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{ecJWK("k1", "ES256", &served.Load().PublicKey)}})
	}))
	t.Cleanup(srv.Close)

	var now atomic.Int64
	now.Store(time.Now().Unix())
	clock := func() time.Time { return time.Unix(now.Load(), 0) }
	cfg := rigIssuer(srv.URL)
	cfg.JWKSURL = srv.URL
	var logs bytes.Buffer
	o, err := NewOIDC([]OIDCIssuer{cfg}, WithOIDCClock(clock), WithOIDCLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	if err != nil {
		t.Fatal(err)
	}

	claims := stdClaims(srv.URL)
	if _, err := o.Verify(context.Background(), signJWT(t, "ES256", old, "k1", claims)); err != nil {
		t.Fatalf("old key: %v", err)
	}

	served.Store(fresh)
	logs.Reset()
	if _, err := o.Verify(context.Background(), signJWT(t, "ES256", fresh, "k1", claims)); err != ErrInvalidCredential || !strings.Contains(logs.String(), "refetch is rate limited") {
		t.Fatalf("inside the window: %v %s", err, logs.String())
	}

	now.Add(31)
	if _, err := o.Verify(context.Background(), signJWT(t, "ES256", fresh, "k1", claims)); err != nil {
		t.Fatalf("after the window: %v %s", err, logs.String())
	}

	if hits.Load() != 2 {
		t.Fatalf("fetches = %d, want 2", hits.Load())
	}
}

// ── two issuers, and finding 2's cross-tenant attempt ───────────────────

func TestOIDCTwoIssuers(t *testing.T) {
	a := newOIDCRig(t, nil)
	b := newOIDCRig(t, nil)
	cfgA, cfgB := rigIssuer(a.srv.URL), rigIssuer(b.srv.URL)
	cfgA.Tenants, cfgB.Tenants = []string{"acme"}, []string{"beta"}
	var logs bytes.Buffer
	o, err := NewOIDC([]OIDCIssuer{cfgA, cfgB}, WithOIDCClock(a.clock), WithOIDCLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	if err != nil {
		t.Fatal(err)
	}

	refuse := func(tok, reason string) {
		t.Helper()
		logs.Reset()
		if _, err := o.Verify(context.Background(), tok); err != ErrInvalidCredential || !strings.Contains(logs.String(), reason) {
			t.Fatalf("err=%v, want reason %q in %s", err, reason, logs.String())
		}
	}

	if id, err := o.Verify(context.Background(), mustTok(a.idp.MintUser("alice", "acme", nil, 0))); err != nil || id.Issuer != a.srv.URL {
		t.Fatalf("issuer A: %+v %v", id, err)
	}

	if id, err := o.Verify(context.Background(), mustTok(b.idp.MintUser("bob", "beta", nil, 0))); err != nil || id.Issuer != b.srv.URL {
		t.Fatalf("issuer B: %+v %v", id, err)
	}

	// A token signed by A but naming B as its issuer is checked against
	// B's keys, and fails there.
	forged := mustTok(a.idp.Token(localdevidp.Spec{Claims: map[string]any{"iss": b.srv.URL, "sub": "alice", "firm": "beta"}}))
	refuse(forged, `kid`)

	// Finding 2: issuer B vouching for a tenant only A may name.
	refuse(mustTok(b.idp.MintUser("mallory", "acme", nil, 0)), "no allowed tenant (produced acme; tenants allows beta)")
}

// ── token checks: local development, typ, max_age (findings 9 and 12) ──

func TestOIDCRefusesALocalDevelopmentTokenUnlessTheIssuerAllowsIt(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	t.Cleanup(srv.Close)
	idp, _ := localdevidp.New(srv.URL, "statefs", nil)
	srv.Config.Handler = idp.Handler()

	cfg := rigIssuer(srv.URL)
	cfg.AllowInsecureHTTP = false
	var logs bytes.Buffer
	o, err := NewOIDC([]OIDCIssuer{cfg}, WithOIDCHTTPClient(srv.Client()), WithOIDCLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	if err != nil {
		t.Fatal(err)
	}

	stamped := mustTok(idp.MintUser("alice", "demo", nil, 0))
	if _, err := o.Verify(context.Background(), stamped); err != ErrInvalidCredential || !strings.Contains(logs.String(), "local_development_only") {
		t.Fatalf("a local-development token at an https issuer: %v %s", err, logs.String())
	}

	// The same provider's token without the mark verifies: the refusal is
	// the mark, not the key.
	unstamped := mustTok(idp.Token(localdevidp.Spec{Claims: map[string]any{"sub": "alice", "firm": "demo", LocalDevelopmentClaim: nil}}))
	if _, err := o.Verify(context.Background(), unstamped); err != nil {
		t.Fatalf("unstamped: %v %s", err, logs.String())
	}

	// And allow_insecure_http accepts the mark (the rig's default).
	r := newOIDCRig(t, nil)
	r.mustAccept(mustTok(r.idp.MintUser("alice", "demo", nil, 0)))
}

func TestOIDCTypCheck(t *testing.T) {
	r := newOIDCRig(t, func(c *OIDCIssuer) { c.Typ = []string{"JWT"} })
	claims := map[string]any{"sub": "alice", "firm": "demo"}
	r.mustAccept(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims}))) // typ JWT
	r.mustAccept(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims, Header: map[string]any{"typ": "application/jwt"}})))
	r.mustRefuse(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims, Header: map[string]any{"typ": "at+jwt"}})), `typ \"at+jwt\" is not accepted`)
	r.mustRefuse(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims, Header: map[string]any{"typ": nil}})), `typ \"\" is not accepted`)

	// Without the setting, typ is not read.
	r = newOIDCRig(t, nil)
	r.mustAccept(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims, Header: map[string]any{"typ": "at+jwt"}})))
}

func TestOIDCMaxAge(t *testing.T) {
	r := newOIDCRig(t, func(c *OIDCIssuer) { c.MaxAge, c.Leeway = "1h", "0s" })
	now := r.clock().Unix()
	claims := func(iat any) map[string]any {
		return map[string]any{"sub": "alice", "firm": "demo", "iat": iat, "exp": now + 3600}
	}

	r.mustAccept(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims(now - 3500)})))
	r.mustRefuse(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims(now - 3700)})), "older than max_age 1h0m0s")
	r.mustRefuse(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims(nil)})), "iat is missing (max_age needs it)")
}

// Check answers the reason Verify only logs (check-token prints it).
func TestOIDCCheckAnswersTheReason(t *testing.T) {
	r := newOIDCRig(t, nil)
	id, err := r.oidc.Check(context.Background(), mustTok(r.idp.MintUser("alice", "nosuch", nil, 0)))
	if err == nil || id.Issuer != r.srv.URL || !strings.Contains(err.Error(), `tenant rule (claim "firm"): no allowed tenant (produced nosuch`) {
		t.Fatalf("%+v %v", id, err)
	}

	if r.logs.Len() != 0 {
		t.Fatalf("Check logged: %s", r.logs.String())
	}

	id, err = r.oidc.Check(context.Background(), mustTok(r.idp.MintUser("alice", "demo", nil, time.Minute)))
	if err != nil || id.Expiry.Unix() != r.now.Load()+60 {
		t.Fatalf("%+v %v", id, err)
	}
}
