// Package localdevidp is the local-development OpenID Connect identity
// provider. It gives a developer's local statefs (the kind cluster, a
// laptop) an issuer to validate id_tokens against without a real
// provider: it publishes /.well-known/openid-configuration and a JWKS,
// and signs ES256 id_tokens for the people registered with it.
//
// It is for local development only — a MOCK, never a production
// provider — but it behaves like a small real one: only a REGISTERED user
// signs in, with the password they registered, on every path (the
// browser sign-in, the device page). Users live in a SQLite file
// (store.go, -db), so they survive a restart; they come from the seed
// file (hashed into the store on every start), from the
// `statefs-localdev-idp user add` subcommand, and — only with
// -allow-signup — from the MOCK sign-up page. An unknown username and a
// wrong password get one and the same refusal.
//
// Two switches, both OFF by default:
//
//   - AllowSignup (-allow-signup): the sign-up page (signup.go) at
//     /signup, linked from both sign-in pages; off, /signup is 404.
//   - AllowMint (-allow-mint): the mint form, POST /token with no
//     grant_type, which signs whatever user, scope, groups and claims the
//     caller names, no password asked. Off, it is 404; POST /token's
//     grants (code, device, refresh) are the token endpoint proper and
//     always answer.
//
// The files:
//
//   - authorize.go: the browser authorization-code flow with PKCE;
//   - native.go: native public clients (a CLI such as parley), whose
//     loopback redirects match on any port (RFC 8252 §7.3);
//   - device.go: the device authorization grant (RFC 8628), for a
//     native client on a machine with no browser;
//   - refresh.go: rotating refresh tokens with reuse detection, for a
//     sign-in that asked for offline_access;
//   - signup.go: the MOCK sign-up (username, email, password; signed in
//     at once, email_verified true, no tenant scope), for the directory's
//     open sign-up accounts (RFC-0031);
//   - store.go: the SQLite user store (bcrypt password hashes);
//   - admin.go: the admin page at /admin (only with -dev-admin and an
//     admin password): the users, the activity, export and reset;
//   - activity.go: the recent sign-ins and refusals, by decoded claims.
//
// A sign-in's id_token is built from the user's row: its subject, email
// (email_verified true), and its own scope, or "openid" plus -login-scope
// (empty by default, so an ordinary user carries no tenant scope and the
// directory seats it nowhere: it arrives as an account).
//
// pages.go renders the MOCK pages. Every token it signs carries
// "local_development_only": true, and the directory refuses such a token
// unless the issuer it trusts it under has allow_insecure_http — which no
// shared or production deployment should set. The binary listens on
// 127.0.0.1 unless told otherwise, and a -key-file and the -db must be
// the owner's alone (0600).
//
// The same type backs the tests of the directory's id_token validator
// (cluster/pkg/auth) and of the /auth/token exchange: besides the good
// token (Token, MintUser) it produces each bad token the validator must
// refuse (expired, wrong audience or issuer, unknown kid, tampered, alg
// none, HS256, signed by another key), so the negative tests and the
// local server share one signer. Those helpers are Go calls, not routes:
// AllowMint governs only the HTTP mint form.
package localdevidp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Banner is printed by the binary and carried in the discovery document
// and every response header, so no one mistakes this for a real provider.
const Banner = "statefs-localdev-idp: a MOCK identity provider for local development only - never trust its tokens anywhere real"

// LocalDevelopmentClaim is stamped true in every token this provider
// signs (the directory's validator reads the same name).
const LocalDevelopmentClaim = "local_development_only"

// DefaultTTL is the lifetime of a minted token when none is asked for;
// MaxTTL is the longest /token will sign.
const (
	DefaultTTL = time.Hour
	MaxTTL     = 30 * 24 * time.Hour
)

// SeedUser is one named user in the seed file. Serving, each one is
// written into the user store on every start (SeedStore: the key is the
// username, Password is hashed, claims.email is the email); a seed user
// with no password is refused there, since it could never sign in. The
// mint form's name=alice (with -allow-mint) and -mint -name alice read
// the file as is and ask no password.
type SeedUser struct {
	User   string            `json:"user"`
	Firm   string            `json:"firm,omitempty"`
	Scope  string            `json:"scope,omitempty"`  // space-separated, e.g. "openid statefs:tenant:demo"
	Groups []string          `json:"groups,omitempty"` // e.g. ["statefs-read", "statefs-write"]
	Claims map[string]string `json:"claims,omitempty"`

	// Password is what every sign-in asks of this user (hashed into the
	// store; MinPasswordLen to MaxPasswordLen bytes).
	Password string `json:"password,omitempty"`

	// PasswordHash is the bcrypt hash of that password, in place of it:
	// what the admin page's export writes, so an exported user signs in
	// with the password it already had. Give one of the two.
	PasswordHash string `json:"password_hash,omitempty"`

	// GivenName and FamilyName are the user's first and last name (the
	// id_token's given_name, family_name and name); optional.
	GivenName  string `json:"given_name,omitempty"`
	FamilyName string `json:"family_name,omitempty"`
}

// Subject is who one token names: the user claim, and optionally the
// firm, scope and groups claims and further string claims.
type Subject struct {
	User   string
	Firm   string            // "" = no firm claim
	Scope  string            // "" = no scope claim
	Groups []string          // nil = no groups claim
	Claims map[string]string // extra string claims
}

// Subject answers the seed user as a Subject.
func (u SeedUser) Subject() Subject {
	claims := map[string]string{}
	for k, v := range u.Claims {
		claims[k] = v
	}

	return Subject{User: u.User, Firm: u.Firm, Scope: u.Scope, Groups: append([]string(nil), u.Groups...), Claims: claims}
}

// IdP is the local-development provider: one ES256 key, one issuer, one
// audience.
type IdP struct {
	Issuer   string
	Audience string
	Seed     map[string]SeedUser // the mint form's name= subjects (AllowMint)

	// Users is who may sign in (store.go). nil = nobody.
	Users *Store

	// AllowSignup serves the sign-up page (signup.go); off, /signup is 404.
	AllowSignup bool

	// AllowMint serves the mint form (POST /token with no grant_type),
	// which signs any claims for whoever asks; off, it is 404.
	AllowMint bool

	// UserClaim and FirmClaim name the claims the user and firm travel
	// in ("sub" and "firm" by default, matching the directory's defaults).
	UserClaim string
	FirmClaim string

	// LoginScope is what a sign-in's id_token adds to "openid" for a user
	// whose row has no scope, with {user} replaced by the username ("" =
	// nothing: no tenant scope).
	LoginScope string

	// LoginTTL is the lifetime of a sign-in's id_token, whichever grant
	// (code, device, refresh) answers it (0 = DefaultTTL).
	LoginTTL time.Duration

	// TrustForwardedFor counts /device entries against the last
	// X-Forwarded-For entry instead of the connection's address. Set it
	// only behind a proxy that sets the header itself (device.go).
	TrustForwardedFor bool

	// Admin serves the admin page at /admin (admin.go); nil = 404 there.
	Admin *Admin

	flow     codeFlow    // the browser sign-in's clients and codes (authorize.go)
	activity activityLog // the recent sign-ins and refusals (activity.go)
	key      *ecdsa.PrivateKey
	kid      string
	now      func() time.Time
}

// New builds a provider. A nil key generates a fresh ES256 key.
func New(issuer, audience string, key *ecdsa.PrivateKey) (*IdP, error) {
	if key == nil {
		var err error
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("localdevidp: generate key: %w", err)
		}
	}

	if key.Curve != elliptic.P256() {
		return nil, errors.New("localdevidp: key must be P-256 (ES256)")
	}

	return &IdP{Issuer: strings.TrimRight(issuer, "/"), Audience: audience, UserClaim: "sub", FirmClaim: "firm",
		key: key, kid: thumbprint(&key.PublicKey), now: time.Now}, nil
}

// SetClock replaces the provider's clock (tests).
func (p *IdP) SetClock(now func() time.Time) { p.now = now }

// KeyID answers the kid its tokens carry.
func (p *IdP) KeyID() string { return p.kid }

// LoadOrCreateKey reads a PEM EC private key from path, or creates one
// (0600, exclusively: an existing file is never overwritten) when the file
// is absent. An existing key file that its group or others may access is
// refused. An empty path answers a fresh in-memory key.
func LoadOrCreateKey(path string) (*ecdsa.PrivateKey, error) {
	if path == "" {
		return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	}

	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return createKeyFile(path)
	}

	if err != nil {
		return nil, fmt.Errorf("localdevidp: key file: %w", err)
	}

	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("localdevidp: key file %s is mode %04o; it must be the owner's alone (chmod 600)", path, info.Mode().Perm())
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("localdevidp: read key: %w", err)
	}

	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("localdevidp: key file is not PEM")
	}

	return x509.ParseECPrivateKey(block.Bytes)
}

func createKeyFile(path string) (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}

	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}

	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("localdevidp: create key: %w", err)
	}

	if _, err := f.Write(pemBytes); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("localdevidp: write key: %w", err)
	}

	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("localdevidp: write key: %w", err)
	}

	return key, nil
}

// LoadSeed reads the seed file:
//
//	{"alice": {"user": "alice", "scope": "openid statefs:tenant:demo", "groups": ["statefs-read"], "claims": {"agentid": "a1"}}}
//
// Keys are lowercased, because the browser sign-in lowercases the
// username it looks up: a seeded password under "Alice" must still be
// asked of "alice". Two keys that differ only in case are refused.
func LoadSeed(path string) (map[string]SeedUser, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("localdevidp: read seed: %w", err)
	}

	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var seed map[string]SeedUser
	if err := dec.Decode(&seed); err != nil {
		return nil, fmt.Errorf("localdevidp: parse seed: %w", err)
	}

	return lowerSeedKeys(seed)
}

func lowerSeedKeys(seed map[string]SeedUser) (map[string]SeedUser, error) {
	out := make(map[string]SeedUser, len(seed))
	for k, u := range seed {
		lower := strings.ToLower(k)
		if _, dup := out[lower]; dup {
			return nil, fmt.Errorf("localdevidp: seed users %q differ only in case", lower)
		}

		out[lower] = u
	}

	return out, nil
}

// CheckTTL bounds a token lifetime the way POST /token does: positive and
// at most MaxTTL.
func CheckTTL(ttl time.Duration) error {
	if ttl <= 0 || ttl > MaxTTL {
		return fmt.Errorf("ttl must be positive and at most %v", MaxTTL)
	}

	return nil
}

// Spec describes ONE token, including every way to make it wrong. The
// zero value of each override means "do the right thing".
type Spec struct {
	Claims map[string]any // merged over the standard claims (iss, aud, iat, exp, nbf, local_development_only); nil deletes one
	TTL    time.Duration  // 0 = DefaultTTL; negative = already expired
	Alg    string         // header alg override ("" = ES256)
	Kid    string         // header kid override ("" = this provider's)
	NoKid  bool           // omit kid from the header
	Header map[string]any // extra header fields (jku, x5u, jwk ... — tests that they are ignored)
	Key    *ecdsa.PrivateKey
	HMAC   []byte // sign HS256 with these bytes instead
	NoSig  bool   // leave the signature empty (alg none)
}

// Token mints one token from a Spec.
func (p *IdP) Token(spec Spec) (string, error) {
	now := p.now()
	ttl := spec.TTL
	if ttl == 0 {
		ttl = DefaultTTL
	}

	payload := map[string]any{"iss": p.Issuer, "aud": p.Audience, "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(ttl).Unix(),
		LocalDevelopmentClaim: true}
	for k, v := range spec.Claims {
		if v == nil {
			delete(payload, k)
			continue
		}

		payload[k] = v
	}

	alg := spec.Alg
	if alg == "" {
		alg = "ES256"
	}

	header := map[string]any{"alg": alg, "typ": "JWT"}
	if !spec.NoKid {
		header["kid"] = p.kid
		if spec.Kid != "" {
			header["kid"] = spec.Kid
		}
	}

	for k, v := range spec.Header {
		header[k] = v
	}

	signing, err := encodeSegments(header, payload)
	if err != nil {
		return "", err
	}

	sig, err := p.sign(signing, alg, spec)
	if err != nil {
		return "", err
	}

	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (p *IdP) sign(signing, alg string, spec Spec) ([]byte, error) {
	if spec.NoSig {
		return nil, nil
	}

	if spec.HMAC != nil {
		return hmacSHA256(spec.HMAC, signing), nil
	}

	key := spec.Key
	if key == nil {
		key = p.key
	}

	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return nil, err
	}

	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return sig, nil
}

// MintUser mints a good token for a user in a firm, with optional extra
// claims (e.g. {"agentid": "a1"}).
func (p *IdP) MintUser(user, firm string, extra map[string]string, ttl time.Duration) (string, error) {
	return p.MintSubject(Subject{User: user, Firm: firm, Claims: extra}, ttl)
}

// MintSubject mints a good token naming s.
func (p *IdP) MintSubject(s Subject, ttl time.Duration) (string, error) {
	return p.Token(Spec{Claims: p.SubjectClaims(s), TTL: ttl})
}

// SubjectClaims is s as token claims.
func (p *IdP) SubjectClaims(s Subject) map[string]any {
	claims := map[string]any{p.UserClaim: s.User}
	for k, v := range s.Claims {
		claims[k] = v
	}

	if s.Firm != "" {
		claims[p.FirmClaim] = s.Firm
	}

	if s.Scope != "" {
		claims["scope"] = s.Scope
	}

	if s.Groups != nil {
		claims["groups"] = s.Groups
	}

	return claims
}

// The bad-token helpers: each takes a good user and firm and breaks
// exactly one thing, so a test names the rule it is pinning.

// MintExpired mints a token whose exp is already past (beyond any leeway).
func (p *IdP) MintExpired(user, firm string) (string, error) {
	return p.Token(Spec{Claims: p.userClaims(user, firm, nil), TTL: -time.Hour})
}

// MintWrongAudience mints a token for some other audience.
func (p *IdP) MintWrongAudience(user, firm string) (string, error) {
	return p.Token(Spec{Claims: p.userClaims(user, firm, map[string]any{"aud": "someone-else"})})
}

// MintWrongIssuer mints a token naming some other issuer.
func (p *IdP) MintWrongIssuer(user, firm string) (string, error) {
	return p.Token(Spec{Claims: p.userClaims(user, firm, map[string]any{"iss": "https://elsewhere.example"})})
}

// MintUnknownKid mints a token whose kid is not in the JWKS.
func (p *IdP) MintUnknownKid(user, firm string) (string, error) {
	return p.Token(Spec{Claims: p.userClaims(user, firm, nil), Kid: "no-such-key"})
}

// MintAlgNone mints an unsigned token declaring alg none.
func (p *IdP) MintAlgNone(user, firm string) (string, error) {
	return p.Token(Spec{Claims: p.userClaims(user, firm, nil), Alg: "none", NoSig: true})
}

// MintHS256 mints a token declaring HS256, signed with secret — the
// classic algorithm-confusion attempt is secret = the public key bytes.
func (p *IdP) MintHS256(user, firm string, secret []byte) (string, error) {
	return p.Token(Spec{Claims: p.userClaims(user, firm, nil), Alg: "HS256", HMAC: secret})
}

// MintForeignKey mints a well-formed ES256 token signed by a DIFFERENT
// key but carrying this provider's kid.
func (p *IdP) MintForeignKey(user, firm string) (string, error) {
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}

	return p.Token(Spec{Claims: p.userClaims(user, firm, nil), Key: other})
}

// Tamper rewrites the user claim of a signed token to name a different
// user, leaving the signature as it was.
func (p *IdP) Tamper(token, newUser string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("localdevidp: not a compact token")
	}

	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", err
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", err
	}

	payload[p.UserClaim] = newUser
	out, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	parts[1] = base64.RawURLEncoding.EncodeToString(out)
	return strings.Join(parts, "."), nil
}

func (p *IdP) userClaims(user, firm string, over map[string]any) map[string]any {
	c := map[string]any{p.UserClaim: user, p.FirmClaim: firm}
	for k, v := range over {
		c[k] = v
	}

	return c
}

// JWKS answers the public key set the provider signs with.
func (p *IdP) JWKS() map[string]any {
	pub := p.key.PublicKey
	x := make([]byte, 32)
	y := make([]byte, 32)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)
	return map[string]any{"keys": []map[string]any{{
		"kty": "EC", "crv": "P-256", "alg": "ES256", "use": "sig", "kid": p.kid,
		"x": base64.RawURLEncoding.EncodeToString(x), "y": base64.RawURLEncoding.EncodeToString(y),
	}}}
}

// Handler serves discovery, the JWKS, POST /token, the browser sign-in
// at /authorize, the device grant at /device_authorization and /device,
// and /signup (404 unless AllowSignup).
func (p *IdP) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.handleDiscovery)
	mux.HandleFunc("OPTIONS /.well-known/openid-configuration", p.handlePreflight)
	mux.HandleFunc("GET /jwks.json", p.handleJWKS)
	mux.HandleFunc("POST /token", p.handleToken)
	mux.HandleFunc("OPTIONS /token", p.handlePreflight)
	mux.HandleFunc("GET /authorize", p.handleAuthorizeGet)
	mux.HandleFunc("POST /authorize", p.handleAuthorizePost)
	mux.HandleFunc("POST /device_authorization", p.handleDeviceAuthorization)
	mux.HandleFunc("GET /device", p.handleDeviceGet)
	mux.HandleFunc("POST /device", p.handleDevicePost)
	mux.HandleFunc("GET /signup", p.handleSignupGet)
	mux.HandleFunc("POST /signup", p.handleSignupPost)
	p.mountAdmin(mux)
	return mux
}

func (p *IdP) respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Local-Development-Only", Banner)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// handleDiscovery answers CORS for the registered clients' origins: a
// browser client reads it to find the authorization and token endpoints.
func (p *IdP) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	p.cors(w, r)
	p.respond(w, http.StatusOK, map[string]any{
		"issuer":                                p.Issuer,
		"jwks_uri":                              p.Issuer + "/jwks.json",
		"authorization_endpoint":                p.Issuer + "/authorize",
		"token_endpoint":                        p.Issuer + "/token",
		"device_authorization_endpoint":         p.Issuer + "/device_authorization",
		"id_token_signing_alg_values_supported": []string{"ES256"},
		"subject_types_supported":               []string{"public"},
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token", DeviceGrantType},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{"openid", OfflineAccess},
		"local_development_only":                true,
		"note":                                  Banner,
	})
}

func (p *IdP) handleJWKS(w http.ResponseWriter, _ *http.Request) {
	p.respond(w, http.StatusOK, p.JWKS())
}

// handleToken is the sign-ins' token endpoint — grant_type
// authorization_code (authorize.go), refresh_token (refresh.go), both
// answering CORS for registered browser origins, and the device grant
// (device.go), which answers none — or, with no grant_type and only when
// AllowMint, the mint form, which signs for whoever asks: form fields
// user, firm, scope, group (repeatable), name (a seed user), ttl
// (seconds), claim.<name>=<value>. Without AllowMint that form is 404.
func (p *IdP) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		p.respond(w, http.StatusBadRequest, map[string]any{"error": "bad form"})
		return
	}

	if grant := r.PostForm.Get("grant_type"); grant != "" {
		p.handleGrant(w, r, grant)
		return
	}

	if !p.AllowMint {
		p.respond(w, http.StatusNotFound, map[string]any{"error": "not_found",
			"error_description": "no mint form here (the provider runs without -allow-mint); send a grant_type"})
		return
	}

	subject, err := p.resolve(r)
	if err != nil {
		p.respond(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	ttl := DefaultTTL
	if v := r.PostForm.Get("ttl"); v != "" {
		secs, perr := parseSeconds(v)
		if perr != nil {
			p.respond(w, http.StatusBadRequest, map[string]any{"error": "ttl must be a positive number of seconds"})
			return
		}

		ttl = secs
	}

	token, err := p.MintSubject(subject, ttl)
	if err != nil {
		p.respond(w, http.StatusInternalServerError, map[string]any{"error": "mint failed"})
		return
	}

	p.recordToken("mint", "", subject.User, token, false)
	p.respond(w, http.StatusOK, map[string]any{"id_token": token, "expires_in": int(ttl.Seconds()), "note": Banner})
}

// handleGrant dispatches a sign-in's grant_type.
func (p *IdP) handleGrant(w http.ResponseWriter, r *http.Request, grant string) {
	switch grant {
	case "authorization_code":
		p.cors(w, r)
		p.handleCodeGrant(w, r)
	case "refresh_token":
		p.cors(w, r)
		p.handleRefreshGrant(w, r)
	case DeviceGrantType:
		p.handleDeviceGrant(w, r)
	default:
		p.oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "authorization_code, refresh_token or "+DeviceGrantType)
	}
}

// resolve merges the seed user (name=) with explicit form fields, which win.
func (p *IdP) resolve(r *http.Request) (Subject, error) {
	s := Subject{Claims: map[string]string{}}
	if name := r.PostForm.Get("name"); name != "" {
		seeded, ok := p.Seed[strings.ToLower(name)]
		if !ok {
			return Subject{}, fmt.Errorf("no seed user %q", name)
		}

		s = seeded.Subject()
	}

	s.User = firstNonEmpty(r.PostForm.Get("user"), s.User)
	s.Firm = firstNonEmpty(r.PostForm.Get("firm"), s.Firm)
	s.Scope = firstNonEmpty(r.PostForm.Get("scope"), s.Scope)
	if groups := r.PostForm["group"]; len(groups) > 0 {
		s.Groups = groups
	}

	for k, vs := range r.PostForm {
		name, found := strings.CutPrefix(k, "claim.")
		if !found || name == "" || len(vs) == 0 {
			continue
		}

		if p.ReservedClaim(name) {
			return Subject{}, fmt.Errorf("claim.%s is set by the provider itself", name)
		}

		s.Claims[name] = vs[0]
	}

	if s.User == "" {
		return Subject{}, errors.New("user is required (or name= a seed user)")
	}

	return s, nil
}

// firstNonEmpty answers a, or b when a is empty.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}

	return b
}

func parseSeconds(v string) (time.Duration, error) {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 || n > int64(MaxTTL/time.Second) {
		return 0, errors.New("bad ttl")
	}

	return time.Duration(n) * time.Second, nil
}

// ReservedClaim answers whether name is a claim the provider sets itself
// (the registered claims, the local-development mark, and the user, firm,
// scope and groups claims, which have fields of their own), which an
// extra claim may not replace: a wrong iss or aud is the test helpers'
// job, not the /token form's.
func (p *IdP) ReservedClaim(name string) bool {
	switch name {
	case "iss", "aud", "exp", "nbf", "iat", "jti", LocalDevelopmentClaim, "scope", "groups", p.UserClaim, p.FirmClaim:
		return true
	}

	return false
}

func encodeSegments(header, payload map[string]any) (string, error) {
	hb, err := json.Marshal(header)
	if err != nil {
		return "", err
	}

	pb, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(pb), nil
}

// thumbprint is the RFC 7638 SHA-256 thumbprint of the public key —
// a stable kid for a persisted key.
func thumbprint(pub *ecdsa.PublicKey) string {
	x := make([]byte, 32)
	y := make([]byte, 32)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)
	canon := fmt.Sprintf(`{"crv":"P-256","kty":"EC","x":"%s","y":"%s"}`,
		base64.RawURLEncoding.EncodeToString(x), base64.RawURLEncoding.EncodeToString(y))
	sum := sha256.Sum256([]byte(canon))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
