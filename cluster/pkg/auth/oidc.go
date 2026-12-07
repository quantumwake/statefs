// Validate-only OIDC (RFC 7519 / OpenID Connect Discovery): the
// directory VERIFIES an id_token an external identity provider already
// issued; it never issues one. Trust is configured per issuer in the
// AUTH_OIDC_CONFIG file (oidcconfig.go): exact iss match, the required
// audience, the algorithms allowed, where the JWKS lives, and the rules
// that map the verified token's claims to tenants, one seat per tenant
// and caps. Nothing the caller sends beside the token is read.
//
// The checks, each pinned by oidc_test.go:
//
//   - alg is an allowlist (default RS256, ES256) and the JWKS key must
//     fit it (kty/crv). alg none and every HS* are refused outright: an
//     HMAC "signed" with the public key bytes is the classic confusion.
//   - the key is chosen by kid from the issuer's own JWKS; a token without
//     a kid matches a JWKS holding exactly one key. An unknown kid, or a
//     signature that fails against a CACHED key (a rotation under the same
//     kid, or a kid-less token's only key), refetches the JWKS at most once
//     per 30 s per issuer and retries once. Keys named in token headers
//     (jku, x5u, jwk, x5c) are never used or fetched; a crit header is
//     refused.
//   - optionally the header typ (e.g. only "JWT", which refuses an access
//     token's "at+jwt").
//   - signature, iss, aud, exp (required), nbf and iat, with a leeway; and
//     optionally max_age, which refuses a token whose iat is older.
//   - a token carrying local_development_only (every token
//     cmd/statefs-localdev-idp signs) is refused unless its issuer has
//     allow_insecure_http.
//   - the claim mapping must yield at least one allowed tenant, and one
//     seat for each.
//   - the JWKS and discovery fetches have a 5 s timeout and a 1 MiB cap,
//     follow no redirects, and need https unless allow_insecure_http is
//     set. A discovery document must name the configured issuer exactly.
//
// An id_token is a BEARER credential: anyone holding it can present it
// until its exp, as often as they like. The directory adds no replay
// guard; what bounds it is the token's own lifetime (and max_age), and
// the acting token minted from it never outlives that exp (api/idtoken.go).
//
// Every refusal is ErrInvalidCredential to the caller; the reason goes
// to the log only (Check answers it, for the check-token command).
package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	oidcFetchTimeout = 5 * time.Second
	oidcFetchCap     = 1 << 20
	oidcRefetchEvery = 30 * time.Second
	oidcMinRSABits   = 2048
	oidcMaxExtras    = 6
	oidcMaxClaimLen  = 256

	// OIDCMaxTokenLen is the largest id_token the validator reads; the
	// /auth/token body cap is sized to fit it.
	OIDCMaxTokenLen = 16 << 10

	// LocalDevelopmentClaim is the claim every token of the
	// local-development provider carries (pkg/localdevidp).
	LocalDevelopmentClaim = "local_development_only"
)

// OIDCSeat is one tenant a verified token proves, the seat in it, and
// the caps the seat acts with.
type OIDCSeat struct {
	Tenant string
	Seat   string
	Caps   []string
	// CapsFromRule: the caps rule produced Caps (false = the default,
	// which never holds manage).
	CapsFromRule bool
}

// OIDCIdentity is what a verified id_token proves.
type OIDCIdentity struct {
	Issuer string
	Seats  []OIDCSeat        // sorted by tenant; empty on success only for an issuer that keys accounts
	Extra  map[string]string // the configured extra claims the token carried as non-empty strings
	Expiry time.Time         // the token's exp, without leeway

	// Nonce is the token's nonce claim ("" when absent): the code
	// exchange (POST /auth/oidc/code) matches it against the one the
	// console sent with the authorization request. Never an input
	// anywhere else.
	Nonce string

	// Signup is the issuer's sign-up policy (RFC-0031): SignupClosed,
	// SignupOpen or SignupInvite. Account is the account's key (the
	// token's sub) whenever the issuer keys accounts: under open and
	// invite, and under closed with a plain seat {"claim": "sub"} rule,
	// so accounts created before sign-up closed keep working. TenantQuota is the tenants one account may
	// create (0 when the issuer keys no accounts).
	Signup      string
	Account     string
	TenantQuota int

	// Email is the token's email claim, lower-cased ("" when absent or
	// not a string); EmailVerified is true only for email_verified true
	// (a JSON boolean, or the string "true" some providers send).
	Email         string
	EmailVerified bool

	// The person's names as the token gives them, for display only and
	// never an authorization input (RFC-0031 display facts): given_name,
	// family_name, name, and preferred_username (the provider's handle,
	// not a statefs username). Each is a printable string of at most 128
	// characters, trimmed, or "".
	GivenName         string
	FamilyName        string
	Name              string
	PreferredUsername string
}

// FullName is how the token names the person: "given family" (either
// alone), else name, else "".
func (id OIDCIdentity) FullName() string {
	if full := strings.TrimSpace(id.GivenName + " " + id.FamilyName); full != "" {
		return full
	}

	return id.Name
}

// VerifiedEmail is the token's email when the provider vouches for it
// (email_verified), else "". It is what the directory may record and
// show as the person's address.
func (id OIDCIdentity) VerifiedEmail() string {
	if !id.EmailVerified {
		return ""
	}

	return id.Email
}

// AccountMaterial is the account binding's material (RFC-0031): the
// issuer and the account key, with no tenant, so one identity carries
// every seat the person holds through this issuer. Its "account" key is
// never among the mapped-seat candidates (Bindings), so an account
// binding can never answer for a mapped seat, nor a mapped-seat binding
// for an account. "" when the issuer keys no accounts (Account is "").
func (id OIDCIdentity) AccountMaterial() string {
	if id.Account == "" {
		return ""
	}

	return BindingMaterial(map[string]string{"iss": id.Issuer, fieldAccount: id.Account})
}

// SeatIn answers the seat the token proves in tenant.
func (id OIDCIdentity) SeatIn(tenant string) (OIDCSeat, bool) {
	for _, s := range id.Seats {
		if s.Tenant == tenant {
			return s, true
		}
	}

	return OIDCSeat{}, false
}

// Tenants answers the tenants the token proves, sorted.
func (id OIDCIdentity) Tenants() []string {
	out := make([]string, 0, len(id.Seats))
	for _, s := range id.Seats {
		out = append(out, s.Tenant)
	}

	return out
}

// OIDC verifies id_tokens for a set of trusted issuers. Safe for
// concurrent use.
type OIDC struct {
	issuers      map[string]*oidcIssuer
	client       *http.Client
	fetchTimeout time.Duration // oidcFetchTimeout; a field only so a test can shorten it
	now          func() time.Time
	log          *slog.Logger
}

// OIDCOption tunes NewOIDC (tests inject a clock and a client).
type OIDCOption func(*OIDC)

// WithOIDCClock replaces the clock.
func WithOIDCClock(now func() time.Time) OIDCOption { return func(o *OIDC) { o.now = now } }

// WithOIDCLogger sets where refusal reasons go (default slog.Default()).
func WithOIDCLogger(l *slog.Logger) OIDCOption { return func(o *OIDC) { o.log = l } }

// WithOIDCHTTPClient replaces the JWKS fetch client (its redirects are
// still refused and its timeout capped).
func WithOIDCHTTPClient(c *http.Client) OIDCOption { return func(o *OIDC) { o.client = c } }

type oidcIssuer struct {
	cfg     OIDCIssuer
	algs    map[string]bool
	typs    map[string]bool // nil = typ unchecked
	leeway  time.Duration
	maxAge  time.Duration // 0 = unchecked
	tenants map[string]bool
	// audiences: the registered audiences (audience or audiences).
	audiences map[string]bool
	// sponsorMaxIdle: how long a sponsor may go without signing in
	// before its agents stop (sponsor_max_idle; DefaultSponsorMaxIdle).
	sponsorMaxIdle time.Duration
	// sponsoredKeyMaxAge: the hard expiry caps of sponsored credentials
	// (RFC-0034; sponsored_api_key_max_age, sponsored_public_key_max_age).
	sponsoredKeyMaxAge SponsoredKeyMaxAge
	extras             []string
	quota              int // the account tenant quota; 0 unless the issuer keys accounts

	tenantRule, seatRule, capsRule, scopesRule *oidcRule

	keysMu sync.RWMutex // guards keys: verifiers read, a refresh swaps
	keys   map[string]oidcKey

	fetchMu     sync.Mutex // one refresh at a time; guards the three below
	jwksURL     string
	lastFetch   time.Time
	everFetched bool

	endpointMu sync.Mutex // guards tokenURL
	tokenURL   string     // the discovered token_endpoint (oidccode.go); "" until read
}

type oidcKey struct {
	pub crypto.PublicKey
	alg string // the JWK's own alg, "" when absent
}

var oidcAllowedAlgs = map[string]bool{"RS256": true, "RS384": true, "RS512": true, "ES256": true, "ES384": true}

// NewOIDC validates the configuration and builds the verifier.
func NewOIDC(cfgs []OIDCIssuer, opts ...OIDCOption) (*OIDC, error) {
	o := &OIDC{issuers: map[string]*oidcIssuer{}, fetchTimeout: oidcFetchTimeout, now: time.Now, log: slog.Default()}
	for _, opt := range opts {
		opt(o)
	}

	if o.client == nil {
		o.client = &http.Client{}
	}

	// Redirects are never followed: a JWKS URL that redirects is a
	// configuration error, not a way to reach somewhere else.
	client := *o.client
	client.Timeout = o.fetchTimeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	o.client = &client

	for _, cfg := range cfgs {
		iss, err := newOIDCIssuer(cfg)
		if err != nil {
			return nil, err
		}

		if _, dup := o.issuers[cfg.Issuer]; dup {
			return nil, fmt.Errorf("auth: oidc issuer %q configured twice", cfg.Issuer)
		}

		o.issuers[cfg.Issuer] = iss
	}

	return o, nil
}

// Issuers answers the configured issuers, sorted by issuer.
func (o *OIDC) Issuers() []OIDCIssuer {
	out := make([]OIDCIssuer, 0, len(o.issuers))
	for _, name := range sortedKeys(o.issuers) {
		out = append(out, o.issuers[name].cfg)
	}

	return out
}

func newOIDCIssuer(cfg OIDCIssuer) (*oidcIssuer, error) {
	iss, err := buildOIDCIssuer(cfg)
	if err != nil {
		return nil, fmt.Errorf("auth: oidc issuer %q: %w", cfg.Issuer, err)
	}

	return iss, nil
}

func buildOIDCIssuer(cfg OIDCIssuer) (*oidcIssuer, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("issuer is required")
	}

	audiences, err := registeredAudiences(cfg)
	if err != nil {
		return nil, err
	}

	idle, err := parseOptionalDuration(cfg.SponsorMaxIdle, maxSponsorMaxIdle)
	if err != nil {
		return nil, fmt.Errorf("sponsor_max_idle %w", err)
	}

	if idle == 0 {
		idle = DefaultSponsorMaxIdle
	}

	keyAges, err := parseSponsoredKeyMaxAge(cfg)
	if err != nil {
		return nil, err
	}

	if err := checkOIDCURL(cfg.Issuer, cfg.AllowInsecureHTTP); err != nil {
		return nil, err
	}

	if cfg.JWKSURL != "" {
		if err := checkOIDCURL(cfg.JWKSURL, cfg.AllowInsecureHTTP); err != nil {
			return nil, fmt.Errorf("jwks_url: %w", err)
		}
	}

	iss := &oidcIssuer{cfg: cfg, algs: map[string]bool{}, leeway: 60 * time.Second, keys: map[string]oidcKey{}, jwksURL: cfg.JWKSURL,
		audiences: audiences, sponsorMaxIdle: idle, sponsoredKeyMaxAge: keyAges}
	if err := iss.checkAlgorithms(cfg.Algorithms); err != nil {
		return nil, err
	}

	if err := iss.checkTimes(cfg); err != nil {
		return nil, err
	}

	if err := iss.checkTyp(cfg.Typ); err != nil {
		return nil, err
	}

	if err := iss.checkMapping(cfg); err != nil {
		return nil, err
	}

	if err := checkCodeExchange(cfg); err != nil {
		return nil, err
	}

	if err := checkPublicClient(cfg.Public, audiences); err != nil {
		return nil, err
	}

	return iss, nil
}

// registeredAudiences reads audience (the one-element shorthand) or
// audiences, never both and never neither; an entry is non-empty and
// appears once.
func registeredAudiences(cfg OIDCIssuer) (map[string]bool, error) {
	if cfg.Audience != "" && cfg.Audiences != nil {
		return nil, errors.New("audience and audiences are exclusive: use audiences for more than one")
	}

	list := cfg.Audiences
	if cfg.Audience != "" {
		list = []string{cfg.Audience}
	}

	if len(list) == 0 {
		return nil, errors.New("audience (or audiences) is required")
	}

	out := make(map[string]bool, len(list))
	for _, a := range list {
		if a == "" {
			return nil, errors.New("audiences must be non-empty strings")
		}

		if out[a] {
			return nil, fmt.Errorf("audience %q is listed twice", a)
		}

		out[a] = true
	}

	return out, nil
}

// RegisteredAudiences answers the issuer's registered audiences, sorted (the
// startup log names them).
func (c OIDCIssuer) RegisteredAudiences() []string {
	if c.Audience != "" {
		return []string{c.Audience}
	}

	out := append([]string(nil), c.Audiences...)
	sort.Strings(out)
	return out
}

func (iss *oidcIssuer) checkAlgorithms(algs []string) error {
	if len(algs) == 0 {
		algs = []string{"RS256", "ES256"}
	}

	for _, a := range algs {
		if !oidcAllowedAlgs[a] {
			return fmt.Errorf("algorithm %q is not allowed (RS256/384/512, ES256/384 only)", a)
		}

		iss.algs[a] = true
	}

	return nil
}

func (iss *oidcIssuer) checkTimes(cfg OIDCIssuer) error {
	if cfg.Leeway != "" {
		d, err := time.ParseDuration(cfg.Leeway)
		if err != nil || d < 0 || d > 10*time.Minute {
			return errors.New("leeway must be a duration between 0 and 10m")
		}

		iss.leeway = d
	}

	d, err := parseOptionalDuration(cfg.MaxAge, 366*24*time.Hour)
	if err != nil {
		return fmt.Errorf("max_age %w", err)
	}

	iss.maxAge = d
	return nil
}

func (iss *oidcIssuer) checkTyp(typs []string) error {
	if typs == nil {
		return nil
	}

	if len(typs) == 0 {
		return errors.New("typ, when set, must list at least one value")
	}

	iss.typs = map[string]bool{}
	for _, t := range typs {
		if t == "" {
			return errors.New("typ values must be non-empty")
		}

		iss.typs[normalizeTyp(t)] = true
	}

	return nil
}

// normalizeTyp compares typ the way RFC 7515 §4.1.9 says to: case
// insensitive, with an omitted "application/" prefix.
func normalizeTyp(t string) string {
	t = strings.ToLower(t)
	return strings.TrimPrefix(t, "application/")
}

// checkOIDCURL requires https, or http only when the operator said so.
func checkOIDCURL(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("not an absolute URL")
	}

	if u.Scheme == "https" || (u.Scheme == "http" && allowHTTP) {
		return nil
	}

	return errors.New("must be https (allow_insecure_http is for local development only)")
}

// Verify validates an id_token. The error is always ErrInvalidCredential;
// the reason is logged.
func (o *OIDC) Verify(ctx context.Context, token string) (OIDCIdentity, error) {
	id, err := o.Check(ctx, token)
	if err != nil {
		o.log.Warn("oidc id_token refused", "issuer", id.Issuer, "reason", err.Error())
		return OIDCIdentity{}, ErrInvalidCredential
	}

	return id, nil
}

// Check is Verify that answers the refusal's reason instead of logging
// it — for an operator's check-token, never for a caller. On a refusal
// the identity carries the issuer when the token named a trusted one.
func (o *OIDC) Check(ctx context.Context, token string) (OIDCIdentity, error) {
	if len(token) > OIDCMaxTokenLen {
		return OIDCIdentity{}, errors.New("token too large")
	}

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return OIDCIdentity{}, errors.New("not a compact JWT")
	}

	var hdr map[string]any
	if err := decodeSegment(parts[0], &hdr); err != nil {
		return OIDCIdentity{}, fmt.Errorf("header: %w", err)
	}

	var payload map[string]any
	if err := decodeSegment(parts[1], &payload); err != nil {
		return OIDCIdentity{}, fmt.Errorf("payload: %w", err)
	}

	issName, _ := payload["iss"].(string)
	iss, ok := o.issuers[issName]
	if !ok {
		return OIDCIdentity{}, fmt.Errorf("issuer %q is not trusted", issName)
	}

	named := OIDCIdentity{Issuer: iss.cfg.Issuer}
	if err := iss.checkHeader(hdr); err != nil {
		return named, err
	}

	alg, _ := hdr["alg"].(string)
	kid, _ := hdr["kid"].(string)
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return named, errors.New("signature is not base64url")
	}

	if err := o.verifySigned(ctx, iss, kid, alg, []byte(parts[0]+"."+parts[1]), sig); err != nil {
		return named, err
	}

	exp, err := o.checkClaims(iss, payload)
	if err != nil {
		return named, err
	}

	seats, account, err := iss.mapClaims(payload)
	if err != nil {
		return named, err
	}

	return iss.identity(payload, seats, account, exp), nil
}

// VerifyAccount is Verify for the routes that serve ACCOUNTS (RFC-0031:
// the account routes and the exchange): a token the mapping seats
// nowhere is not refused when its issuer keys accounts (open or invite
// sign-up, or a plain seat {"claim": "sub"} rule, which keeps an
// existing account working after sign-up is closed). It then answers the account key and
// no seats; whether that account exists, and what it may do, is the
// directory's to decide. Every other refusal is Verify's, logged the
// same way, and Verify itself is unchanged.
func (o *OIDC) VerifyAccount(ctx context.Context, token string) (OIDCIdentity, error) {
	id, err := o.checkAccount(ctx, token)
	if err != nil {
		o.log.Warn("oidc id_token refused", "issuer", id.Issuer, "reason", err.Error())
		return OIDCIdentity{}, ErrInvalidCredential
	}

	return id, nil
}

func (o *OIDC) checkAccount(ctx context.Context, token string) (OIDCIdentity, error) {
	id, err := o.Check(ctx, token)
	if err == nil {
		return id, nil
	}

	// Only a token the mapping refused gets a second reading; every other
	// refusal (signature, issuer, audience, time) stands. Re-run the
	// checks that precede the mapping rather than trusting a reason text.
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(token) > OIDCMaxTokenLen {
		return id, err
	}

	var payload map[string]any
	if decodeSegment(parts[1], &payload) != nil {
		return id, err
	}

	issName, _ := payload["iss"].(string)
	iss, ok := o.issuers[issName]
	if !ok || !iss.keysAccounts() {
		return id, err
	}

	var hdr map[string]any
	if decodeSegment(parts[0], &hdr) != nil || iss.checkHeader(hdr) != nil {
		return id, err
	}

	alg, _ := hdr["alg"].(string)
	kid, _ := hdr["kid"].(string)
	sig, decErr := base64.RawURLEncoding.DecodeString(parts[2])
	if decErr != nil || o.verifySigned(ctx, iss, kid, alg, []byte(parts[0]+"."+parts[1]), sig) != nil {
		return id, err
	}

	exp, claimsErr := o.checkClaims(iss, payload)
	if claimsErr != nil {
		return id, claimsErr
	}

	account, seatErr := iss.singleSeat(payload)
	if seatErr != nil {
		return id, seatErr
	}

	// The mapping's own claim may still be malformed: that refuses.
	seats, mapErr := iss.mappedSeats(payload, true)
	if mapErr != nil {
		return id, mapErr
	}

	return iss.identity(payload, seats, account, exp), nil
}

// identity assembles what a verified token proves.
func (iss *oidcIssuer) identity(payload map[string]any, seats []OIDCSeat, account string, exp time.Time) OIDCIdentity {
	id := OIDCIdentity{Issuer: iss.cfg.Issuer, Seats: seats, Extra: map[string]string{}, Expiry: exp,
		Signup: iss.cfg.signup(), Account: account, TenantQuota: iss.quota}
	id.Email, id.EmailVerified = emailClaims(payload)
	id.Nonce, _ = payload["nonce"].(string)
	id.GivenName = displayClaim(payload, "given_name")
	id.FamilyName = displayClaim(payload, "family_name")
	id.Name = displayClaim(payload, "name")
	id.PreferredUsername = displayClaim(payload, "preferred_username")
	for _, name := range iss.extras {
		raw, _ := lookupClaim(payload, name)
		if v, ok := claimString(raw); ok {
			id.Extra[name] = v
		}
	}

	return id
}

// emailClaims reads email (lower-cased, at most oidcMaxClaimLen) and
// email_verified.
func emailClaims(p map[string]any) (string, bool) {
	email, _ := p["email"].(string)
	email = strings.ToLower(strings.TrimSpace(email))
	if len(email) > oidcMaxClaimLen || !strings.Contains(email, "@") {
		email = ""
	}

	switch v := p["email_verified"].(type) {
	case bool:
		return email, v && email != ""
	case string:
		return email, v == "true" && email != ""
	}

	return email, false
}

// displayClaimMaxLen bounds a name a token may set.
const displayClaimMaxLen = 128

// displayClaim reads claim as a display string: printable (claimString),
// trimmed, at most displayClaimMaxLen characters; "" otherwise.
func displayClaim(p map[string]any, claim string) string {
	v, ok := claimString(p[claim])
	if !ok {
		return ""
	}

	v = strings.TrimSpace(v)
	if utf8.RuneCountInString(v) > displayClaimMaxLen {
		return ""
	}

	return v
}

func (iss *oidcIssuer) checkHeader(hdr map[string]any) error {
	alg, _ := hdr["alg"].(string)
	if !iss.algs[alg] {
		return fmt.Errorf("alg %q is not allowed", alg)
	}

	if _, crit := hdr["crit"]; crit {
		return errors.New("crit header is not supported")
	}

	if iss.typs == nil {
		return nil
	}

	typ, _ := hdr["typ"].(string)
	if !iss.typs[normalizeTyp(typ)] {
		return fmt.Errorf("typ %q is not accepted for this issuer", typ)
	}

	return nil
}

// checkClaims checks the registered claims and answers exp.
func (o *OIDC) checkClaims(iss *oidcIssuer, p map[string]any) (time.Time, error) {
	if err := iss.checkAudience(p); err != nil {
		return time.Time{}, err
	}

	now := o.now()
	exp, ok := numericDate(p["exp"])
	if !ok {
		return time.Time{}, errors.New("exp is missing")
	}

	if !now.Before(exp.Add(iss.leeway)) {
		return time.Time{}, errors.New("token expired")
	}

	if raw, present := p["nbf"]; present {
		nbf, ok := numericDate(raw)
		if !ok || now.Add(iss.leeway).Before(nbf) {
			return time.Time{}, errors.New("token not yet valid")
		}
	}

	if err := iss.checkIssuedAt(p, now); err != nil {
		return time.Time{}, err
	}

	if err := iss.checkLocalDevelopment(p); err != nil {
		return time.Time{}, err
	}

	return exp, nil
}

func (iss *oidcIssuer) checkIssuedAt(p map[string]any, now time.Time) error {
	raw, present := p["iat"]
	if !present && iss.maxAge > 0 {
		return errors.New("iat is missing (max_age needs it)")
	}

	if !present {
		return nil
	}

	iat, ok := numericDate(raw)
	if !ok || now.Add(iss.leeway).Before(iat) {
		return errors.New("iat is in the future")
	}

	if iss.maxAge > 0 && now.After(iat.Add(iss.maxAge+iss.leeway)) {
		return fmt.Errorf("token is older than max_age %v", iss.maxAge)
	}

	return nil
}

// checkLocalDevelopment refuses a local-development token at an issuer
// that is not flagged for local development.
func (iss *oidcIssuer) checkLocalDevelopment(p map[string]any) error {
	v, present := p[LocalDevelopmentClaim]
	if !present || v == false || iss.cfg.AllowInsecureHTTP {
		return nil
	}

	return errors.New("token is marked local_development_only and this issuer is not allow_insecure_http")
}

// claimString accepts a non-empty string of at most oidcMaxClaimLen bytes
// with no control characters (a NUL would not survive the store).
func claimString(v any) (string, bool) {
	s, ok := v.(string)
	if !ok || s == "" || len(s) > oidcMaxClaimLen {
		return "", false
	}

	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}

	return s, true
}

// checkAudience accepts a token whose aud holds at least one registered
// audience. aud is a string or an array of strings; anything else, or an
// array holding a non-string, is refused. When aud holds more than one
// value, a present azp must be a registered audience as well (OIDC Core
// §2 and §3.1.3.7): the party the token was issued to has to be one this
// directory registered, not merely one that named it among several.
func (iss *oidcIssuer) checkAudience(p map[string]any) error {
	auds, ok := audienceList(p["aud"])
	if !ok {
		return errors.New("audience mismatch: aud is missing, or not a string or an array of strings")
	}

	if !iss.anyRegistered(auds) {
		return errors.New("audience mismatch: no registered audience in aud")
	}

	if len(auds) < 2 {
		return nil
	}

	raw, present := p["azp"]
	if !present {
		return nil
	}

	azp, isString := raw.(string)
	if !isString || !iss.audiences[azp] {
		return fmt.Errorf("azp %v is not a registered audience (aud holds several values)", raw)
	}

	return nil
}

// anyRegistered: at least one of auds is a registered audience.
func (iss *oidcIssuer) anyRegistered(auds []string) bool {
	for _, a := range auds {
		if iss.audiences[a] {
			return true
		}
	}

	return false
}

// audienceList reads aud as a list: a string is one value, an array
// must hold strings only. ok=false for anything else, and for an empty
// array.
func audienceList(aud any) ([]string, bool) {
	if s, isString := aud.(string); isString {
		return []string{s}, s != ""
	}

	arr, isArray := aud.([]any)
	if !isArray || len(arr) == 0 {
		return nil, false
	}

	out := make([]string, 0, len(arr))
	for _, a := range arr {
		s, isString := a.(string)
		if !isString {
			return nil, false
		}

		out = append(out, s)
	}

	return out, true
}

// SponsorMaxIdle answers how long an account of issuer may go without
// signing in before the agents it sponsors stop (sponsor_max_idle).
// ok=false: issuer is not trusted (any more), so no sign-in of its
// accounts can keep an agent working.
func (o *OIDC) SponsorMaxIdle(issuer string) (time.Duration, bool) {
	iss, ok := o.issuers[issuer]
	if !ok {
		return 0, false
	}

	return iss.sponsorMaxIdle, true
}

// SponsoredKeyMaxAge is the longest a sponsored credential may live, by
// kind (RFC-0034).
type SponsoredKeyMaxAge struct {
	APIKey    time.Duration
	PublicKey time.Duration
}

// SponsoredKeyMaxAges answers issuer's caps. ok=false: issuer is not
// trusted (any more), so nothing may be minted under it.
func (o *OIDC) SponsoredKeyMaxAges(issuer string) (SponsoredKeyMaxAge, bool) {
	iss, ok := o.issuers[issuer]
	if !ok {
		return SponsoredKeyMaxAge{}, false
	}

	return iss.sponsoredKeyMaxAge, true
}

// parseSponsoredKeyMaxAge reads the two caps, with their defaults.
func parseSponsoredKeyMaxAge(cfg OIDCIssuer) (SponsoredKeyMaxAge, error) {
	out := SponsoredKeyMaxAge{APIKey: DefaultSponsoredAPIKeyMaxAge, PublicKey: DefaultSponsoredPublicKeyMaxAge}
	api, err := parseOptionalDuration(cfg.SponsoredAPIKeyMaxAge, maxSponsoredKeyMaxAge)
	if err != nil {
		return out, fmt.Errorf("sponsored_api_key_max_age %w", err)
	}

	pub, err := parseOptionalDuration(cfg.SponsoredPublicKeyMaxAge, maxSponsoredKeyMaxAge)
	if err != nil {
		return out, fmt.Errorf("sponsored_public_key_max_age %w", err)
	}

	if api > 0 {
		out.APIKey = api
	}

	if pub > 0 {
		out.PublicKey = pub
	}

	return out, nil
}

func numericDate(v any) (time.Time, bool) {
	f, ok := v.(float64)
	if !ok || f < 0 || f > 1e11 {
		return time.Time{}, false
	}

	return time.Unix(int64(f), 0), true
}

func decodeSegment(seg string, into any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}

	return json.Unmarshal(b, into)
}

// ── keys ────────────────────────────────────────────────────────────────

// verifySigned checks the signature. A failure against a key that came
// from the cache (not fetched for this token) may be a rotation the cache
// has not seen, so it costs one rate-limited refresh and one retry.
func (o *OIDC) verifySigned(ctx context.Context, iss *oidcIssuer, kid, alg string, signed, sig []byte) error {
	key, fresh, err := o.keyFor(ctx, iss, kid, alg)
	if err != nil {
		return err
	}

	err = verifySignature(alg, key, signed, sig)
	if err == nil || fresh {
		return err
	}

	refreshed, rerr := o.refreshLimited(ctx, iss)
	if rerr != nil {
		return fmt.Errorf("%w (and the refetch failed: %v)", err, rerr)
	}

	if !refreshed {
		return fmt.Errorf("%w (refetch is rate limited)", err)
	}

	cached, ok := iss.lookup(kid)
	if !ok {
		return fmt.Errorf("kid %q not in the JWKS", kid)
	}

	if key, err = fitKey(cached, alg); err != nil {
		return err
	}

	return verifySignature(alg, key, signed, sig)
}

// keyFor answers the issuer's key for kid, refetching the JWKS when the
// kid is unknown — at most once per oidcRefetchEvery. fresh reports that
// the key came from a fetch made for this call.
func (o *OIDC) keyFor(ctx context.Context, iss *oidcIssuer, kid, alg string) (crypto.PublicKey, bool, error) {
	if key, ok := iss.lookup(kid); ok {
		pub, err := fitKey(key, alg)
		return pub, false, err
	}

	iss.fetchMu.Lock()
	defer iss.fetchMu.Unlock()

	// Another request may have refreshed while this one waited.
	if key, ok := iss.lookup(kid); ok {
		pub, err := fitKey(key, alg)
		return pub, false, err
	}

	if iss.everFetched && o.now().Sub(iss.lastFetch) < oidcRefetchEvery {
		return nil, false, fmt.Errorf("kid %q not in the cached JWKS (refetch is rate limited)", kid)
	}

	iss.everFetched = true
	iss.lastFetch = o.now()
	if err := o.refresh(ctx, iss); err != nil {
		return nil, false, err
	}

	key, ok := iss.lookup(kid)
	if !ok {
		return nil, false, fmt.Errorf("kid %q not in the JWKS", kid)
	}

	pub, err := fitKey(key, alg)
	return pub, true, err
}

// refreshLimited refetches the JWKS unless one was fetched within
// oidcRefetchEvery; refreshed=false means the limit held.
func (o *OIDC) refreshLimited(ctx context.Context, iss *oidcIssuer) (bool, error) {
	iss.fetchMu.Lock()
	defer iss.fetchMu.Unlock()
	if iss.everFetched && o.now().Sub(iss.lastFetch) < oidcRefetchEvery {
		return false, nil
	}

	iss.everFetched = true
	iss.lastFetch = o.now()
	return true, o.refresh(ctx, iss)
}

func (iss *oidcIssuer) lookup(kid string) (oidcKey, bool) {
	iss.keysMu.RLock()
	defer iss.keysMu.RUnlock()
	return iss.find(kid)
}

// find picks by kid; a token without a kid matches only a JWKS holding
// exactly one key.
func (iss *oidcIssuer) find(kid string) (oidcKey, bool) {
	if kid == "" {
		if len(iss.keys) != 1 {
			return oidcKey{}, false
		}

		for _, k := range iss.keys {
			return k, true
		}
	}

	k, ok := iss.keys[kid]
	return k, ok
}

// fitKey checks the key's type against the alg (and the JWK's own alg).
func fitKey(k oidcKey, alg string) (crypto.PublicKey, error) {
	if k.alg != "" && k.alg != alg {
		return nil, fmt.Errorf("key is for alg %q, token says %q", k.alg, alg)
	}

	switch pub := k.pub.(type) {
	case *rsa.PublicKey:
		if !strings.HasPrefix(alg, "RS") {
			return nil, fmt.Errorf("RSA key cannot verify %s", alg)
		}

		return pub, nil
	case *ecdsa.PublicKey:
		want := map[string]elliptic.Curve{"ES256": elliptic.P256(), "ES384": elliptic.P384()}[alg]
		if want == nil || pub.Curve != want {
			return nil, fmt.Errorf("EC key (curve %s) cannot verify %s", pub.Curve.Params().Name, alg)
		}

		return pub, nil
	}

	return nil, errors.New("unsupported key type")
}

func (o *OIDC) refresh(ctx context.Context, iss *oidcIssuer) error {
	if iss.jwksURL == "" {
		uri, err := o.discover(ctx, iss)
		if err != nil {
			return err
		}

		iss.jwksURL = uri
	}

	body, err := o.get(ctx, iss.jwksURL)
	if err != nil {
		return fmt.Errorf("jwks fetch: %w", err)
	}

	keys, err := parseJWKS(body)
	if err != nil {
		return fmt.Errorf("jwks parse: %w", err)
	}

	iss.keysMu.Lock()
	iss.keys = keys
	iss.keysMu.Unlock()
	return nil
}

// discoveryDoc is the part of an issuer's discovery document the
// directory reads: where the keys are (the verifier) and where codes are
// redeemed (the code exchange, oidccode.go).
type discoveryDoc struct {
	Issuer        string `json:"issuer"`
	JWKSURI       string `json:"jwks_uri"`
	TokenEndpoint string `json:"token_endpoint"`
}

// discoveryDocument fetches the issuer's discovery document, which must
// name the configured issuer exactly (OpenID Connect Discovery §4.3).
func (o *OIDC) discoveryDocument(ctx context.Context, iss *oidcIssuer) (discoveryDoc, error) {
	body, err := o.get(ctx, strings.TrimRight(iss.cfg.Issuer, "/")+"/.well-known/openid-configuration")
	if err != nil {
		return discoveryDoc{}, fmt.Errorf("discovery fetch: %w", err)
	}

	var doc discoveryDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return discoveryDoc{}, fmt.Errorf("discovery parse: %w", err)
	}

	if doc.Issuer != iss.cfg.Issuer {
		return discoveryDoc{}, fmt.Errorf("discovery document names issuer %q, configured %q", doc.Issuer, iss.cfg.Issuer)
	}

	return doc, nil
}

// discover reads jwks_uri from the issuer's discovery document.
func (o *OIDC) discover(ctx context.Context, iss *oidcIssuer) (string, error) {
	doc, err := o.discoveryDocument(ctx, iss)
	if err != nil {
		return "", err
	}

	if err := checkOIDCURL(doc.JWKSURI, iss.cfg.AllowInsecureHTTP); err != nil {
		return "", fmt.Errorf("discovered jwks_uri: %w", err)
	}

	return doc.JWKSURI, nil
}

func (o *OIDC) get(ctx context.Context, rawURL string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, o.fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := o.client.Do(req)
	if err != nil {
		return nil, err
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcFetchCap+1))
	if err != nil {
		return nil, err
	}

	if len(body) > oidcFetchCap {
		return nil, errors.New("response exceeds 1 MiB")
	}

	return body, nil
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Crv string `json:"crv"`
	N   string `json:"n"`
	E   string `json:"e"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// parseJWKS reads the usable signature keys by kid, skipping (not
// failing on) keys of an unknown type or use.
func parseJWKS(body []byte) (map[string]oidcKey, error) {
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, err
	}

	out := map[string]oidcKey{}
	for _, k := range set.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}

		pub, err := k.public()
		if err != nil {
			continue
		}

		out[k.Kid] = oidcKey{pub: pub, alg: k.Alg}
	}

	if len(out) == 0 {
		return nil, errors.New("no usable keys")
	}

	return out, nil
}

func (k jwk) public() (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		n, err := bigFromB64(k.N)
		if err != nil {
			return nil, err
		}

		e, err := bigFromB64(k.E)
		if err != nil || !e.IsInt64() || e.Int64() < 3 || e.Int64() > 1<<31-1 {
			return nil, errors.New("bad RSA exponent")
		}

		if n.BitLen() < oidcMinRSABits {
			return nil, errors.New("RSA key too small")
		}

		return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
	case "EC":
		curve := map[string]elliptic.Curve{"P-256": elliptic.P256(), "P-384": elliptic.P384()}[k.Crv]
		if curve == nil {
			return nil, errors.New("unsupported curve")
		}

		x, err := bigFromB64(k.X)
		if err != nil {
			return nil, err
		}

		y, err := bigFromB64(k.Y)
		if err != nil {
			return nil, err
		}

		pub := &ecdsa.PublicKey{Curve: curve, X: x, Y: y}
		if !curve.IsOnCurve(x, y) {
			return nil, errors.New("point is not on the curve")
		}

		return pub, nil
	}

	return nil, errors.New("unsupported kty")
}

func bigFromB64(s string) (*big.Int, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil || len(b) == 0 {
		return nil, errors.New("bad base64url integer")
	}

	return new(big.Int).SetBytes(b), nil
}

// ── signatures ──────────────────────────────────────────────────────────

func verifySignature(alg string, key crypto.PublicKey, signed, sig []byte) error {
	h, digest := hashFor(alg, signed)
	switch pub := key.(type) {
	case *rsa.PublicKey:
		if err := rsa.VerifyPKCS1v15(pub, h, digest, sig); err != nil {
			return errors.New("signature does not verify")
		}

		return nil
	case *ecdsa.PublicKey:
		size := (pub.Curve.Params().BitSize + 7) / 8
		if len(sig) != 2*size {
			return errors.New("ECDSA signature has the wrong length")
		}

		r := new(big.Int).SetBytes(sig[:size])
		s := new(big.Int).SetBytes(sig[size:])
		if !ecdsa.Verify(pub, digest, r, s) {
			return errors.New("signature does not verify")
		}

		return nil
	}

	return errors.New("unsupported key type")
}

func hashFor(alg string, signed []byte) (crypto.Hash, []byte) {
	switch alg {
	case "RS384", "ES384":
		d := sha512.Sum384(signed)
		return crypto.SHA384, d[:]
	case "RS512":
		d := sha512.Sum512(signed)
		return crypto.SHA512, d[:]
	}

	d := sha256.Sum256(signed)
	return crypto.SHA256, d[:]
}

// ── bindings ────────────────────────────────────────────────────────────

// KindJWTClaims is the authenticator kind a verified id_token resolves
// through: its material is a canonical JSON object binding some of the
// token's claims for one issuer.
const KindJWTClaims = "jwt_claims"

// ClaimBinding is one candidate binding a token could satisfy: its
// canonical material and how many claims (issuer included) it pins.
type ClaimBinding struct {
	Material string
	Size     int
}

// BindingMaterial renders claims as the canonical material: a JSON object
// with sorted keys and no insignificant whitespace — what an operator
// writes into a jwt_claims authenticator.
func BindingMaterial(claims map[string]string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(claims) // map keys are marshalled sorted
	return strings.TrimRight(buf.String(), "\n")
}

// DefaultBinding is the binding a seat on first sight is created with:
// the issuer, the tenant and the seat.
func (id OIDCIdentity) DefaultBinding(s OIDCSeat) string {
	return BindingMaterial(map[string]string{"iss": id.Issuer, fieldTenant: s.Tenant, fieldSeat: s.Seat})
}

// Bindings enumerates every binding the token satisfies for one seat: the
// issuer plus any non-empty subset of {seat, tenant, extras present}.
func (id OIDCIdentity) Bindings(s OIDCSeat) []ClaimBinding {
	names := []string{fieldSeat, fieldTenant}
	values := map[string]string{fieldSeat: s.Seat, fieldTenant: s.Tenant}
	extras := make([]string, 0, len(id.Extra))
	for k := range id.Extra {
		extras = append(extras, k)
	}

	sort.Strings(extras)
	for _, k := range extras {
		names = append(names, k)
		values[k] = id.Extra[k]
	}

	var out []ClaimBinding
	for mask := 1; mask < 1<<len(names); mask++ {
		claims := map[string]string{"iss": id.Issuer}
		for i, n := range names {
			if mask&(1<<i) != 0 {
				claims[n] = values[n]
			}
		}

		out = append(out, ClaimBinding{Material: BindingMaterial(claims), Size: len(claims)})
	}

	return out
}
