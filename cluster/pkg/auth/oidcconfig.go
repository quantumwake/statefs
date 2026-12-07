// oidcconfig.go is the trust file the directory reads at startup
// (AUTH_OIDC_CONFIG) and the claim mapping it declares: which issuers
// are trusted, and how a verified token's claims become tenants, a seat
// per tenant and the caps that seat acts with.
//
// The file is {"issuers": [ ... ]}. Each issuer pins the token checks
// (issuer, audience or audiences, jwks_url, algorithms, leeway, max_age,
// typ, allow_insecure_http) and maps claims with RULES of one shape:
//
//	{"claim": "<name or dotted.path>", "prefix": "...", "pattern": "...", "map": {"<value>": "<result>"}, "default": [...]}
//
// How a rule reads its claim:
//
//   - A claim whose value is one string yields that string, unless the
//     rule has a prefix or a pattern: then the string is a space-separated
//     list (the OAuth "scope" spelling). A JSON array of strings is a list
//     (the "scp" and "groups" spelling). Numbers, booleans and objects are
//     refused.
//   - prefix keeps the list items that start with it and strips it.
//   - pattern matches each item whole, e.g. "statefs:{tenant}:{seat}:active".
//     A field ({tenant}, {seat}, {cap}) is one or more characters with no
//     ':'; every other character, the trailing "active" included, must be
//     literally there.
//   - map translates the rule's value; a value not in the map is dropped.
//   - default (caps only) applies when the rule yields nothing.
//
// The rules an issuer carries:
//
//   - tenant: zero or more tenant slugs. Only slugs on the issuer's own
//     "tenants" allowlist survive, and _cluster can never be listed, so it
//     can never be produced. No surviving tenant refuses the token. An
//     allowlisted slug with no tenant yet is refused until a tenant is
//     created under that slug; from then on this issuer seats into it.
//   - seat: exactly one value, the same for every tenant, or the token is
//     refused. A list needs a prefix or a pattern to get there.
//   - scopes: instead of tenant and seat (a file with both is refused), a
//     pattern carrying {tenant} and {seat}: each matching item is one
//     (tenant, seat) pair. This is how the identity provider ACTIVATES a
//     seat: a tenant with no matching item (no ":active" scope, say) has
//     no seat in this token. The seat then comes from the scope string
//     itself, so a scopes rule is safe only with a provider that does not
//     grant whatever scopes a client asks for.
//   - caps: read, write, own, manage; unknown values are dropped. A caps
//     pattern with {tenant} applies each cap to the tenant named in the
//     same item only (translated through the tenant rule's map, when it
//     has one, exactly as the tenant rule translates it). Nothing produced
//     = the rule's default, or read, write, own. manage is never a
//     default: it comes only from a value the caps rule actually produced.
//     An empty default is refused (it would read as no default at all).
//
// Sign-up (RFC-0031, accounts). An issuer is one of two SHAPES, and has
// one of three sign-up policies.
//
// The shapes:
//
//   - MAPPED: a tenant rule (with its tenants allowlist) or a scopes
//     rule. The mapping seats a token into tenants, as described above.
//   - ACCOUNTS ONLY: no tenant rule and no scopes rule. The issuer seats
//     nobody by mapping; every token it accepts is an ACCOUNT, keyed by
//     its subject, whose seats are the ones the account created or was
//     invited to. It needs exactly seat: {"claim": "sub"} and lists no
//     tenants, under every policy. A seat rule other than {"claim":
//     "sub"} with no tenant or scopes rule is refused, and so is a
//     tenants list with no rule to produce it: neither shape can be
//     written by half and read as the other.
//
// The policies:
//
//   - signup: "closed" (the default). NEW accounts are refused. An issuer
//     whose seat rule is exactly {"claim": "sub"} still KEYS accounts, so
//     an account that already exists keeps working: it signs in to its
//     seats, redeems invitations, leaves, and creates organizations up to
//     tenant_quota (closing sign-up does not lock out existing
//     accounts). A mapped closed issuer is otherwise exactly as
//     above: a token the mapping seats nowhere, with no account, is
//     refused. An accounts-only issuer may be closed: that is the shape a
//     provider of accounts has once sign-up stops.
//   - signup: "open": a token the mapping seats nowhere is still a
//     verified person, whose account is created on first use
//     (POST /api/v1/account), who may create a tenant (up to
//     tenant_quota) or redeem a person invitation through the
//     directory's /api/v1/account routes. It needs exactly seat:
//     {"claim": "sub"}: the subject is the account's key,
//     {"iss","account"} in the binding (AccountMaterial). A seat rule may
//     sit beside a scopes rule, where it names the account and nothing
//     else. The mapping still seats mapped tenants exactly as under
//     closed.
//   - signup: "invite": invitation only. An existing account is exactly
//     as under closed. A NEW account is created only by redeeming a valid
//     person invitation (POST /api/v1/account/invitations/redeem): the
//     invitation is checked first, and the account and its seat are one
//     transaction, so a refused invitation creates nothing. Every other
//     route refuses a new account with 403 signup_closed. It needs
//     exactly seat: {"claim": "sub"}, as open does.
//   - tenant_quota (default 3, at most 1000) is how many tenants one
//     account may create. It applies to every issuer that keys accounts,
//     under every policy, and is refused on an issuer that keys none (a
//     closed issuer without a plain sub seat rule), so nobody reads it as
//     a limit that is not enforced.
//
// Audiences (an issuer may register more than one; aud must hold one of
// them):
//
//   - audiences: ["statefs", "parley"] registers every client id whose
//     tokens this directory accepts; audience: "statefs" is the
//     one-element shorthand. A file that sets both, or neither, is
//     refused, and so is an empty or repeated entry.
//   - A token is accepted when its aud (a string, or an array of
//     strings) holds at least one registered audience.
//   - When aud is an array of more than one value and the token carries
//     azp (the party the token was issued to, OIDC Core §2), azp must be
//     a registered audience too: a token minted for an unregistered
//     client that merely lists this directory among its audiences is
//     refused. A single-valued aud is not checked against azp.
//
// Sponsored agents (RFC-0031 phase 2):
//
//   - sponsor_max_idle (a Go duration, default 168h, at most a year): an
//     organization admin who signed in through this issuer may enroll
//     agents (api/idtoken.go, agentMintSponsor). Each such agent works
//     only while its sponsor has signed in (an id_token exchange or an
//     account call) within this window; past it the agent's exchanges and
//     tickets answer 403 sponsor_inactive until the sponsor signs in
//     again. The same window applies to sponsored credentials (RFC-0034).
//
// Sponsored credentials (RFC-0034): an api key or a public key minted
// from a sign-in through this issuer also carries a hard expiry.
//
//   - sponsored_api_key_max_age (a Go duration, default 2160h = 90 days,
//     at most 366 days) and sponsored_public_key_max_age (default 8760h =
//     365 days, at most 366 days): the longest such a credential may live.
//     A mint that asks for no expiry gets the longest; one that asks for
//     longer is refused. Credentials minted any other way are not
//     affected.
//
// The code exchange (POST /auth/oidc/code, oidccode.go): a browser
// console hands its authorization code to the directory, which redeems
// it at the issuer's token endpoint. client_id must be one of the
// issuer's audiences. Two optional fields:
//
//   - token_endpoint: an https URL that overrides the discovery
//     document's token_endpoint (never guessed from the issuer).
//   - redirect_uris: the exact redirect_uri values the directory passes
//     on (e.g. ["https://home.example.com/sso/callback"]). Unset, any
//     is passed on and the provider enforces its own registered list.
//
// The file is read once; a change needs a restart. Anything wrong with it
// (unreadable, an unknown field, trailing data, null, no issuer, an
// invalid rule) stops the directory from starting.
package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// OIDCConfig is the AUTH_OIDC_CONFIG file.
type OIDCConfig struct {
	Issuers []OIDCIssuer `json:"issuers"`
}

// OIDCIssuer is one trusted issuer.
type OIDCIssuer struct {
	Issuer            string    `json:"issuer"`              // exact match on iss (and on the discovery document's issuer)
	Audience          string    `json:"audience,omitempty"`  // one registered audience: shorthand for audiences: [audience]
	Audiences         []string  `json:"audiences,omitempty"` // the registered audiences; aud must hold at least one (exclusive with audience)
	JWKSURL           string    `json:"jwks_url"`            // default: jwks_uri from <issuer>/.well-known/openid-configuration
	Algorithms        []string  `json:"algorithms"`          // default RS256, ES256
	Leeway            string    `json:"leeway"`              // a Go duration; default 60s
	MaxAge            string    `json:"max_age"`             // optional: refuse a token whose iat is older (needs iat)
	Typ               []string  `json:"typ"`                 // optional: the header typ values accepted (e.g. ["JWT"] refuses at+jwt)
	AllowInsecureHTTP bool      `json:"allow_insecure_http"` // permit http:// and local_development_only tokens (local dev only)
	Tenants           []string  `json:"tenants"`             // the tenant slugs this issuer may produce
	Tenant            *OIDCRule `json:"tenant"`
	Seat              *OIDCRule `json:"seat"`
	Caps              *OIDCRule `json:"caps"`
	Scopes            *OIDCRule `json:"scopes"` // replaces tenant + seat: a pattern with {tenant} and {seat}
	Extra             []string  `json:"extra"`  // further claims a jwt_claims binding may pin (e.g. "agentid")

	// Signup is "closed" (default), "open" or "invite" (RFC-0031
	// accounts); TenantQuota is how many tenants one account may create
	// (0 = DefaultTenantQuota), on an issuer that keys accounts.
	Signup      string `json:"signup,omitempty"`
	TenantQuota int    `json:"tenant_quota,omitempty"`

	// SponsorMaxIdle is how long an account of this issuer may go without
	// signing in before the agents it sponsors stop working (a Go
	// duration; "" = DefaultSponsorMaxIdle). See the file doc.
	SponsorMaxIdle string `json:"sponsor_max_idle,omitempty"`

	// SponsoredAPIKeyMaxAge and SponsoredPublicKeyMaxAge are the hard
	// expiry caps of sponsored credentials minted from a sign-in through
	// this issuer (Go durations; "" = the defaults). See the file doc.
	SponsoredAPIKeyMaxAge    string `json:"sponsored_api_key_max_age,omitempty"`
	SponsoredPublicKeyMaxAge string `json:"sponsored_public_key_max_age,omitempty"`

	// The code exchange (POST /auth/oidc/code, oidccode.go): the directory
	// redeems a browser console's authorization code server to server.
	// TokenEndpoint overrides the discovery document's token_endpoint
	// ("" = discovered; never guessed). RedirectURIs, when set, is the
	// exact list of redirect_uri values the exchange passes on (the
	// console's https://<host>/sso/callback); unset, any is passed on and
	// the provider enforces its own registered list.
	TokenEndpoint string   `json:"token_endpoint,omitempty"`
	RedirectURIs  []string `json:"redirect_uris,omitempty"`

	// Public, when set, lists the issuer at GET /auth/providers with its
	// public client, so a client needs only the directory's URL to sign
	// in (oidcproviders.go).
	Public *OIDCPublicClient `json:"public,omitempty"`
}

// DefaultSponsorMaxIdle is sponsor_max_idle when the file sets none: 7
// days (RFC-0034, Q1). maxSponsorMaxIdle bounds what it may say: a year.
// The two sponsored-credential caps default to 90 days (api keys) and
// 365 days (public keys) and may say at most 366 days (RFC-0034, Q2).
const (
	DefaultSponsorMaxIdle           = 7 * 24 * time.Hour
	maxSponsorMaxIdle               = 366 * 24 * time.Hour
	DefaultSponsoredAPIKeyMaxAge    = 90 * 24 * time.Hour
	DefaultSponsoredPublicKeyMaxAge = 365 * 24 * time.Hour
	maxSponsoredKeyMaxAge           = 366 * 24 * time.Hour
)

// Sign-up policies and the default quota (RFC-0031).
const (
	SignupClosed       = "closed"
	SignupOpen         = "open"
	SignupInvite       = "invite"
	DefaultTenantQuota = 3
	maxTenantQuota     = 1000
)

// signup answers the issuer's policy, "" read as closed.
func (c OIDCIssuer) signup() string {
	if c.Signup == "" {
		return SignupClosed
	}

	return c.Signup
}

// accountsOnly: no tenant rule and no scopes rule. The issuer seats
// nobody by mapping; every token it accepts is an account.
func (c OIDCIssuer) accountsOnly() bool { return c.Tenant == nil && c.Scopes == nil }

// keysAccounts: the issuer's tokens carry an account key: open or invite
// sign-up (which require a plain sub seat), or a plain sub seat rule
// under closed.
func (c OIDCIssuer) keysAccounts() bool {
	return c.signup() != SignupClosed || plainSubRule(c.Seat)
}

// plainSubRule: the rule is exactly {"claim": "sub"}, the only shape an
// account may be keyed by. A map, prefix, pattern or another claim could
// fold two people into one account.
func plainSubRule(r *OIDCRule) bool {
	return r != nil && r.Claim == "sub" && r.Prefix == "" && r.Pattern == "" && r.Map == nil && r.Default == nil
}

// OIDCRule maps one claim to values (see the file doc).
type OIDCRule struct {
	Claim   string            `json:"claim"`
	Prefix  string            `json:"prefix,omitempty"`
	Pattern string            `json:"pattern,omitempty"`
	Map     map[string]string `json:"map,omitempty"`
	Default []string          `json:"default,omitempty"`
}

// LoadOIDCConfig reads and parses the AUTH_OIDC_CONFIG file. The rules
// themselves are checked by NewOIDC.
func LoadOIDCConfig(path string) ([]OIDCIssuer, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("auth: oidc config: %w", err)
	}

	return ParseOIDCConfig(raw)
}

// ParseOIDCConfig parses the file's bytes: one JSON object, no unknown
// field, nothing after it, at least one issuer.
func ParseOIDCConfig(raw []byte) ([]OIDCIssuer, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg *OIDCConfig
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("auth: oidc config: %w", err)
	}

	if cfg == nil {
		return nil, errors.New("auth: oidc config: the file is null")
	}

	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("auth: oidc config: trailing data after the object")
	}

	if len(cfg.Issuers) == 0 {
		return nil, errors.New("auth: oidc config: no issuers")
	}

	return cfg.Issuers, nil
}

// NewOIDCFromFile is LoadOIDCConfig then NewOIDC: what the directory runs
// at startup and what check-token runs.
func NewOIDCFromFile(path string, opts ...OIDCOption) (*OIDC, error) {
	cfgs, err := LoadOIDCConfig(path)
	if err != nil {
		return nil, err
	}

	return NewOIDC(cfgs, opts...)
}

// ── rules ──────────────────────────────────────────────────────────────

// Rule names, which are also the fields a pattern may carry.
const (
	ruleTenant = "tenant"
	ruleSeat   = "seat"
	ruleCaps   = "caps"
	ruleScopes = "scopes"

	fieldTenant  = "tenant"
	fieldSeat    = "seat"
	fieldCap     = "cap"
	fieldAccount = "account" // the account binding's key (RFC-0031); never a mapped-seat key
)

var tenantSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.@-]{0,62}$`)

// oidcRule is a checked OIDCRule.
type oidcRule struct {
	name    string
	cfg     OIDCRule
	out     string         // the field the rule produces (and map translates)
	re      *regexp.Regexp // nil unless a pattern
	fields  map[string]bool
	listy   bool // prefix or pattern: a string claim is a space-separated list
	mapping map[string]string
}

// ruleShape is what each rule may carry.
type ruleShape struct {
	out      string
	fields   map[string]bool // fields a pattern may hold
	required []string        // fields a pattern must hold
	prefix   bool
	needsPat bool
	mapOK    bool
	defOK    bool
}

var ruleShapes = map[string]ruleShape{
	ruleTenant: {out: fieldTenant, fields: map[string]bool{fieldTenant: true}, required: []string{fieldTenant}, prefix: true, mapOK: true},
	ruleSeat:   {out: fieldSeat, fields: map[string]bool{fieldSeat: true}, required: []string{fieldSeat}, prefix: true, mapOK: true},
	ruleCaps:   {out: fieldCap, fields: map[string]bool{fieldCap: true, fieldTenant: true}, required: []string{fieldCap}, prefix: true, mapOK: true, defOK: true},
	ruleScopes: {out: fieldSeat, fields: map[string]bool{fieldTenant: true, fieldSeat: true}, required: []string{fieldTenant, fieldSeat}, needsPat: true},
}

func newOIDCRule(name string, cfg OIDCRule) (*oidcRule, error) {
	shape := ruleShapes[name]
	r := &oidcRule{name: name, cfg: cfg, out: shape.out, mapping: cfg.Map, listy: cfg.Prefix != "" || cfg.Pattern != ""}
	if strings.TrimSpace(cfg.Claim) == "" {
		return nil, fmt.Errorf("%s rule: claim is required", name)
	}

	if cfg.Prefix != "" && cfg.Pattern != "" {
		return nil, fmt.Errorf("%s rule: prefix and pattern are exclusive", name)
	}

	if cfg.Prefix != "" && !shape.prefix {
		return nil, fmt.Errorf("%s rule: takes a pattern, not a prefix", name)
	}

	if shape.needsPat && cfg.Pattern == "" {
		return nil, fmt.Errorf("%s rule: a pattern is required", name)
	}

	if cfg.Map != nil && !shape.mapOK {
		return nil, fmt.Errorf("%s rule: map is not supported here", name)
	}

	if len(cfg.Map) == 0 && cfg.Map != nil {
		return nil, fmt.Errorf("%s rule: an empty map drops every value", name)
	}

	if cfg.Default != nil && !shape.defOK {
		return nil, fmt.Errorf("%s rule: only the caps rule takes a default", name)
	}

	if cfg.Pattern == "" {
		return r, nil
	}

	re, fields, err := compilePattern(cfg.Pattern, shape)
	if err != nil {
		return nil, fmt.Errorf("%s rule: pattern %q: %w", name, cfg.Pattern, err)
	}

	r.re, r.fields = re, fields
	return r, nil
}

// compilePattern turns "statefs:{tenant}:{seat}:active" into an anchored
// regexp whose fields are named groups of one or more non-':' characters.
// Two fields with nothing between them could split one item two ways, so
// they are refused.
func compilePattern(pat string, shape ruleShape) (*regexp.Regexp, map[string]bool, error) {
	var b strings.Builder
	b.WriteString("^")
	fields := map[string]bool{}
	lastWasField := false
	rest := pat
	for rest != "" {
		open := strings.IndexAny(rest, "{}")
		if open < 0 {
			b.WriteString(regexp.QuoteMeta(rest))
			break
		}

		if rest[open] == '}' {
			return nil, nil, errors.New("an unmatched '}'")
		}

		if open > 0 {
			b.WriteString(regexp.QuoteMeta(rest[:open]))
			lastWasField = false
		}

		end := strings.IndexByte(rest[open:], '}')
		if end < 0 {
			return nil, nil, errors.New("an unclosed '{'")
		}

		field := rest[open+1 : open+end]
		if !shape.fields[field] || fields[field] {
			return nil, nil, fmt.Errorf("field {%s} is unknown here or repeated", field)
		}

		if lastWasField {
			return nil, nil, errors.New("two fields need literal text between them")
		}

		fields[field] = true
		lastWasField = true
		b.WriteString("(?P<" + field + ">[^:]+?)")
		rest = rest[open+end+1:]
	}

	for _, f := range shape.required {
		if !fields[f] {
			return nil, nil, fmt.Errorf("field {%s} is required", f)
		}
	}

	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, nil, err
	}

	return re, fields, nil
}

// describe names the rule the way an operator wrote it.
func (r *oidcRule) describe() string {
	d := fmt.Sprintf("claim %q", r.cfg.Claim)
	if r.cfg.Prefix != "" {
		d += fmt.Sprintf(", prefix %q", r.cfg.Prefix)
	}

	if r.cfg.Pattern != "" {
		d += fmt.Sprintf(", pattern %q", r.cfg.Pattern)
	}

	if r.cfg.Map != nil {
		d += ", map"
	}

	return d
}

func (r *oidcRule) fail(format string, args ...any) error {
	return fmt.Errorf("%s rule (%s): %s", r.name, r.describe(), fmt.Sprintf(format, args...))
}

// results applies the rule to a payload: each result maps a field to its
// value. present=false means the claim is absent.
func (r *oidcRule) results(p map[string]any) ([]map[string]string, bool, error) {
	raw, present := lookupClaim(p, r.cfg.Claim)
	if !present || raw == nil {
		return nil, false, nil
	}

	items, err := r.items(raw)
	if err != nil {
		return nil, true, err
	}

	var out []map[string]string
	for _, item := range items {
		res, ok := r.one(item)
		if ok {
			out = append(out, res)
		}
	}

	return out, true, nil
}

func (r *oidcRule) items(raw any) ([]string, error) {
	switch v := raw.(type) {
	case string:
		if r.listy {
			return strings.Fields(v), nil
		}

		return []string{v}, nil
	case []any:
		if !r.listy && r.name == ruleSeat {
			return nil, r.fail("the claim is a list; a seat needs a prefix or a pattern to pick one item")
		}

		items := make([]string, 0, len(v))
		for i, it := range v {
			s, ok := it.(string)
			if !ok {
				return nil, r.fail("list item %d is not a string", i)
			}

			items = append(items, s)
		}

		return items, nil
	}

	return nil, r.fail("the claim is not a string or a list of strings")
}

// one maps one item: prefix or pattern, then map, then the value check.
func (r *oidcRule) one(item string) (map[string]string, bool) {
	res := map[string]string{}
	switch {
	case r.re != nil:
		m := r.re.FindStringSubmatch(item)
		if m == nil {
			return nil, false
		}

		for i, name := range r.re.SubexpNames() {
			if name != "" {
				res[name] = m[i]
			}
		}
	case r.cfg.Prefix != "":
		v, ok := strings.CutPrefix(item, r.cfg.Prefix)
		if !ok {
			return nil, false
		}

		res[r.out] = v
	default:
		res[r.out] = item
	}

	if r.mapping != nil {
		v, ok := r.mapping[res[r.out]]
		if !ok {
			return nil, false
		}

		res[r.out] = v
	}

	for _, v := range res {
		if _, ok := claimString(v); !ok {
			return nil, false
		}
	}

	return res, true
}

// lookupClaim reads a claim by its exact name first (a namespaced claim
// such as "https://example.com/tenant" carries dots of its own), then as a
// dotted path into nested objects.
func lookupClaim(p map[string]any, name string) (any, bool) {
	if v, ok := p[name]; ok {
		return v, true
	}

	var cur any = p
	for _, part := range strings.Split(name, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}

		if cur, ok = obj[part]; !ok {
			return nil, false
		}
	}

	return cur, true
}

// ── the issuer's mapping ────────────────────────────────────────────────

// checkMapping validates the issuer's rules and allowlist.
func (iss *oidcIssuer) checkMapping(cfg OIDCIssuer) error {
	if err := iss.checkSignup(cfg); err != nil {
		return err
	}

	if err := iss.checkTenants(cfg); err != nil {
		return err
	}

	if err := iss.checkRuleSet(cfg); err != nil {
		return err
	}

	if err := iss.checkMapValues(); err != nil {
		return err
	}

	return iss.checkExtras(cfg.Extra)
}

// checkSignup validates signup, the account key and tenant_quota, and
// records the quota.
func (iss *oidcIssuer) checkSignup(cfg OIDCIssuer) error {
	switch cfg.Signup {
	case "", SignupClosed, SignupOpen, SignupInvite:
	default:
		return fmt.Errorf("signup %q must be closed, open or invite", cfg.Signup)
	}

	if cfg.signup() != SignupClosed && !plainSubRule(cfg.Seat) {
		return fmt.Errorf(`signup: %s needs exactly seat: {"claim": "sub"} (the account's key; no map, prefix or pattern)`, cfg.Signup)
	}

	// No tenant rule and no scopes rule: an issuer of accounts only, under
	// any policy, so its seat rule is the account's key and nothing else.
	if cfg.accountsOnly() && !plainSubRule(cfg.Seat) {
		return errors.New(`with no tenant rule and no scopes rule this issuer issues accounts only, which needs exactly seat: {"claim": "sub"}; to seat people by mapping, add a tenant rule and tenants (or a scopes rule)`)
	}

	if !cfg.keysAccounts() && cfg.TenantQuota != 0 {
		return errors.New(`tenant_quota applies only to an issuer that keys accounts (signup open or invite, or seat: {"claim": "sub"}); this one has no accounts to limit`)
	}

	if !cfg.keysAccounts() {
		return nil
	}

	if cfg.TenantQuota < 0 || cfg.TenantQuota > maxTenantQuota {
		return fmt.Errorf("tenant_quota must be 0 (the default, %d) to %d", DefaultTenantQuota, maxTenantQuota)
	}

	iss.quota = cfg.TenantQuota
	if iss.quota == 0 {
		iss.quota = DefaultTenantQuota
	}

	return nil
}

func (iss *oidcIssuer) checkTenants(cfg OIDCIssuer) error {
	tenants := cfg.Tenants
	// An issuer with no tenant rule and no scopes rule maps nobody: it is
	// an issuer of accounts only, open, invite or closed, and lists no
	// tenants (a list with nothing to produce it would read as a mapping
	// that is not there).
	if cfg.accountsOnly() && len(tenants) == 0 {
		iss.tenants = map[string]bool{}
		return nil
	}

	if cfg.accountsOnly() {
		return errors.New("tenants needs a tenant rule (or a scopes rule) to produce them; an issuer of accounts only lists none")
	}

	if len(tenants) == 0 {
		return errors.New("tenants is required: the slugs this issuer may produce")
	}

	iss.tenants = map[string]bool{}
	for _, t := range tenants {
		if t == ClusterTenantSlug {
			return fmt.Errorf("tenants may never list %s", ClusterTenantSlug)
		}

		if !tenantSlugRe.MatchString(t) || iss.tenants[t] {
			return fmt.Errorf("tenant %q is not a slug, or is repeated", t)
		}

		iss.tenants[t] = true
	}

	return nil
}

func (iss *oidcIssuer) checkRuleSet(cfg OIDCIssuer) error {
	// A plain seat {"claim": "sub"} rule may sit beside scopes: it then
	// names the account and nothing else (scopes still carries every
	// mapped seat), under every policy, so accounts that already exist
	// still work when sign-up is closed (RFC-0031).
	if cfg.Scopes != nil && (cfg.Tenant != nil || (cfg.Seat != nil && !plainSubRule(cfg.Seat))) {
		return errors.New("scopes replaces the tenant and seat rules; configure one or the other")
	}

	// A tenant rule needs a seat rule; with neither tenant nor scopes,
	// checkSignup already required the account's seat rule.
	if cfg.Scopes == nil && cfg.Seat == nil {
		return errors.New("a tenant rule and a seat rule are required (or one scopes rule)")
	}

	rules := map[string]**oidcRule{ruleTenant: &iss.tenantRule, ruleSeat: &iss.seatRule, ruleCaps: &iss.capsRule, ruleScopes: &iss.scopesRule}
	given := map[string]*OIDCRule{ruleTenant: cfg.Tenant, ruleSeat: cfg.Seat, ruleCaps: cfg.Caps, ruleScopes: cfg.Scopes}
	for name, rc := range given {
		if rc == nil {
			continue
		}

		r, err := newOIDCRule(name, *rc)
		if err != nil {
			return err
		}

		*rules[name] = r
	}

	return nil
}

// checkMapValues refuses a map or a default that could only produce
// something the issuer may not: a tenant off the allowlist, an unknown
// cap, or manage as a default.
func (iss *oidcIssuer) checkMapValues() error {
	if r := iss.tenantRule; r != nil {
		for from, to := range r.mapping {
			if !iss.tenants[to] {
				return fmt.Errorf("tenant rule: map %q -> %q names a tenant not in tenants", from, to)
			}
		}
	}

	r := iss.capsRule
	if r == nil {
		return nil
	}

	for from, to := range r.mapping {
		if !ValidCap(to) {
			return fmt.Errorf("caps rule: map %q -> %q is not read, write, own or manage", from, to)
		}
	}

	if r.cfg.Default != nil && len(r.cfg.Default) == 0 {
		return errors.New("caps rule: an empty default would mean read, write, own; omit it or list the caps")
	}

	for _, c := range r.cfg.Default {
		if c == CapManage || !ValidCap(c) {
			return fmt.Errorf("caps rule: default %q must be read, write or own (manage only from the claim itself)", c)
		}
	}

	return nil
}

func (iss *oidcIssuer) checkExtras(extra []string) error {
	if len(extra) > oidcMaxExtras {
		return fmt.Errorf("at most %d extra claims", oidcMaxExtras)
	}

	seen := map[string]bool{}
	for _, e := range extra {
		// "iss", "seat" and "tenant" are the binding vocabulary's own keys.
		if e == "" || e == "iss" || e == fieldSeat || e == fieldTenant || e == fieldAccount || seen[e] {
			return fmt.Errorf("extra claim %q is empty, reserved or repeated", e)
		}

		seen[e] = true
		iss.extras = append(iss.extras, e)
	}

	return nil
}

// mapClaims turns a verified payload into the seats it proves and, when
// the issuer keys accounts, the account's key (the seat rule's value).
//
//   - Accounts only: no mapped seat ever; the token is the account.
//   - Open or invite: a mapping that seats nowhere is no refusal; the
//     token is then an account with no mapped seat (RFC-0031).
//   - Closed: the mapping must seat the token, as it always had to; a
//     plain sub seat rule also answers the key, so an existing account
//     keeps working (VerifyAccount reads a token the mapping refused).
func (iss *oidcIssuer) mapClaims(p map[string]any) ([]OIDCSeat, string, error) {
	if iss.cfg.accountsOnly() {
		account, err := iss.singleSeat(p)
		return nil, account, err
	}

	if iss.cfg.signup() == SignupClosed {
		return iss.mapClosed(p)
	}

	account, err := iss.singleSeat(p)
	if err != nil {
		return nil, "", err
	}

	seats, err := iss.mappedSeats(p, true)
	return seats, account, err
}

// mapClosed is mapClaims for a MAPPED issuer under closed sign-up.
func (iss *oidcIssuer) mapClosed(p map[string]any) ([]OIDCSeat, string, error) {
	seats, err := iss.mappedSeats(p, false)
	if err != nil || !iss.plainSubSeat() {
		return seats, "", err
	}

	// Closed, but keyed: the account (if one exists) keeps working.
	account, seatErr := iss.singleSeat(p)
	if seatErr != nil {
		return seats, "", nil
	}

	return seats, account, nil
}

// plainSubSeat: the seat rule is exactly {"claim": "sub"}, the only
// shape an account may be keyed by.
func (iss *oidcIssuer) plainSubSeat() bool { return plainSubRule(iss.cfg.Seat) }

// keysAccounts: the issuer's tokens carry an account key (RFC-0031).
func (iss *oidcIssuer) keysAccounts() bool { return iss.cfg.keysAccounts() }

// mappedSeats is the mapping's seats; allowNone answers none (instead of
// a refusal) when the mapping's claim is absent or yields no allowed
// tenant — open sign-up's reading. A malformed claim refuses either way.
func (iss *oidcIssuer) mappedSeats(p map[string]any, allowNone bool) ([]OIDCSeat, error) {
	pairs, err := iss.tenantSeatPairs(p, allowNone)
	if err != nil {
		return nil, err
	}

	caps, err := iss.capsByTenant(p)
	if err != nil {
		return nil, err
	}

	seats := make([]OIDCSeat, 0, len(pairs))
	for _, tenant := range sortedKeys(pairs) {
		c, explicit := caps.forTenant(tenant, iss.capsDefault())
		seats = append(seats, OIDCSeat{Tenant: tenant, Seat: pairs[tenant], Caps: c, CapsFromRule: explicit})
	}

	return seats, nil
}

// tenantSeatPairs answers tenant -> seat.
func (iss *oidcIssuer) tenantSeatPairs(p map[string]any, allowNone bool) (map[string]string, error) {
	// An issuer of accounts only maps nobody.
	if iss.tenantRule == nil && iss.scopesRule == nil {
		return map[string]string{}, nil
	}

	if iss.scopesRule != nil {
		return iss.scopePairs(p, allowNone)
	}

	tenants, err := iss.allowedTenants(p, allowNone)
	if err != nil {
		return nil, err
	}

	if len(tenants) == 0 {
		return map[string]string{}, nil
	}

	seat, err := iss.singleSeat(p)
	if err != nil {
		return nil, err
	}

	pairs := map[string]string{}
	for _, t := range tenants {
		pairs[t] = seat
	}

	return pairs, nil
}

func (iss *oidcIssuer) scopePairs(p map[string]any, allowNone bool) (map[string]string, error) {
	r := iss.scopesRule
	results, present, err := r.results(p)
	if err != nil {
		return nil, err
	}

	if !present && allowNone {
		return map[string]string{}, nil
	}

	if !present {
		return nil, r.fail("the claim is missing")
	}

	pairs := map[string]string{}
	var dropped []string
	for _, res := range results {
		t, s := res[fieldTenant], res[fieldSeat]
		if !iss.allowed(t) {
			dropped = append(dropped, t)
			continue
		}

		if prev, dup := pairs[t]; dup && prev != s {
			return nil, r.fail("tenant %q has two seats (%q and %q)", t, prev, s)
		}

		pairs[t] = s
	}

	if len(pairs) == 0 && !allowNone {
		return nil, r.fail("no item yields an allowed tenant and its seat%s", droppedNote(dropped, iss.tenants))
	}

	return pairs, nil
}

func (iss *oidcIssuer) allowedTenants(p map[string]any, allowNone bool) ([]string, error) {
	r := iss.tenantRule
	results, present, err := r.results(p)
	if err != nil {
		return nil, err
	}

	if !present && allowNone {
		return nil, nil
	}

	if !present {
		return nil, r.fail("the claim is missing")
	}

	seen := map[string]bool{}
	var out, dropped []string
	for _, res := range results {
		t := res[fieldTenant]
		if !iss.allowed(t) {
			dropped = append(dropped, t)
			continue
		}

		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}

	if len(out) == 0 && !allowNone {
		return nil, r.fail("no allowed tenant%s", droppedNote(dropped, iss.tenants))
	}

	return out, nil
}

func (iss *oidcIssuer) singleSeat(p map[string]any) (string, error) {
	r := iss.seatRule
	results, present, err := r.results(p)
	if err != nil {
		return "", err
	}

	if !present {
		return "", r.fail("the claim is missing")
	}

	distinct := map[string]bool{}
	for _, res := range results {
		distinct[res[fieldSeat]] = true
	}

	if len(distinct) != 1 {
		return "", r.fail("produced %d values; a seat needs exactly one", len(distinct))
	}

	for s := range distinct {
		return s, nil
	}

	return "", nil
}

// allowed: on the issuer's allowlist, and never _cluster (which the
// allowlist cannot hold either; checked twice on purpose).
func (iss *oidcIssuer) allowed(tenant string) bool {
	return tenant != ClusterTenantSlug && iss.tenants[tenant]
}

func (iss *oidcIssuer) capsDefault() []string {
	if iss.capsRule != nil && len(iss.capsRule.cfg.Default) > 0 {
		return canonicalCaps(iss.capsRule.cfg.Default)
	}

	return canonicalCaps(DefaultCaps)
}

// capSet is a caps rule's result: caps for every tenant, and caps scoped
// to one tenant by a {tenant} field in the same item.
type capSet struct {
	all       map[string]bool
	perTenant map[string]map[string]bool
}

func (iss *oidcIssuer) capsByTenant(p map[string]any) (capSet, error) {
	set := capSet{all: map[string]bool{}, perTenant: map[string]map[string]bool{}}
	r := iss.capsRule
	if r == nil {
		return set, nil
	}

	results, _, err := r.results(p)
	if err != nil {
		return set, err
	}

	for _, res := range results {
		c := res[fieldCap]
		if !ValidCap(c) {
			continue // unknown caps are dropped
		}

		t, scoped := res[fieldTenant]
		if !scoped {
			set.all[c] = true
			continue
		}

		// The item names its tenant the way the IdP spells it; the tenant
		// rule's map (if any) turns that into the slug forTenant looks up.
		t, ok := iss.tenantSlugOf(t)
		if !ok {
			continue
		}

		if set.perTenant[t] == nil {
			set.perTenant[t] = map[string]bool{}
		}

		set.perTenant[t][c] = true
	}

	return set, nil
}

// tenantSlugOf translates a tenant as an IdP spells it into the slug the
// tenant rule would produce: through the rule's map when it has one (a
// value not in the map is dropped, as there), unchanged otherwise.
func (iss *oidcIssuer) tenantSlugOf(raw string) (string, bool) {
	if iss.tenantRule == nil || iss.tenantRule.mapping == nil {
		return raw, true
	}

	slug, ok := iss.tenantRule.mapping[raw]
	return slug, ok
}

// forTenant answers the tenant's caps and whether the rule produced them
// (false = the default, which never holds manage).
func (c capSet) forTenant(tenant string, def []string) ([]string, bool) {
	got := map[string]bool{}
	for k := range c.all {
		got[k] = true
	}

	for k := range c.perTenant[tenant] {
		got[k] = true
	}

	if len(got) == 0 {
		return def, false
	}

	return canonicalCaps(sortedKeys(got)), true
}

// canonicalCaps orders caps read, write, own, manage.
func canonicalCaps(caps []string) []string {
	has := map[string]bool{}
	for _, c := range caps {
		has[c] = true
	}

	out := make([]string, 0, len(caps))
	for _, c := range AllCaps {
		if has[c] {
			out = append(out, c)
		}
	}

	return out
}

func droppedNote(dropped []string, allowed map[string]bool) string {
	if len(dropped) == 0 {
		return ""
	}

	return fmt.Sprintf(" (produced %s; tenants allows %s)", strings.Join(dropped, ", "), strings.Join(sortedKeys(allowed), ", "))
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	sort.Strings(out)
	return out
}

// parseOptionalDuration parses a positive duration; "" is zero.
func parseOptionalDuration(raw string, max time.Duration) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}

	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 || d > max {
		return 0, fmt.Errorf("must be a duration between 0 and %v", max)
	}

	return d, nil
}
