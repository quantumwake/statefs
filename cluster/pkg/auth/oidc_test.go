package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// oidcRig is the local-development IdP served over httptest, with a shared test clock,
// a count of JWKS fetches, and a swappable provider (key rotation).
type oidcRig struct {
	t       *testing.T
	srv     *httptest.Server
	idp     *localdevidp.IdP
	cur     atomic.Pointer[localdevidp.IdP]
	jwksHit atomic.Int64
	now     atomic.Int64 // unix seconds
	logs    *bytes.Buffer
	oidc    *OIDC
}

func (r *oidcRig) clock() time.Time { return time.Unix(r.now.Load(), 0) }

func newOIDCRig(t *testing.T, tweak func(*OIDCIssuer)) *oidcRig {
	t.Helper()
	r := &oidcRig{t: t, logs: &bytes.Buffer{}}
	r.now.Store(1_800_000_000)
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/jwks.json" {
			r.jwksHit.Add(1)
		}

		r.cur.Load().Handler().ServeHTTP(w, req)
	}))
	t.Cleanup(r.srv.Close)
	r.idp = r.newIdP()
	r.cur.Store(r.idp)
	r.rebuild(tweak)
	return r
}

func (r *oidcRig) newIdP() *localdevidp.IdP {
	idp, err := localdevidp.New(r.srv.URL, "statefs", nil)
	if err != nil {
		r.t.Fatal(err)
	}

	idp.SetClock(r.clock)
	return idp
}

// rigIssuer is the rig's default trust: tenant from "firm", seat from
// "sub", on an allowlist of the tenants the tests name.
func rigIssuer(issuer string) OIDCIssuer {
	return OIDCIssuer{Issuer: issuer, Audience: "statefs", AllowInsecureHTTP: true,
		Tenants: []string{"demo", "acme", "f", "other"},
		Tenant:  &OIDCRule{Claim: "firm"}, Seat: &OIDCRule{Claim: "sub"}, Extra: []string{"agentid"}}
}

func (r *oidcRig) rebuild(tweak func(*OIDCIssuer)) {
	cfg := rigIssuer(r.srv.URL)
	if tweak != nil {
		tweak(&cfg)
	}

	o, err := NewOIDC([]OIDCIssuer{cfg}, WithOIDCClock(r.clock),
		WithOIDCLogger(slog.New(slog.NewTextHandler(r.logs, nil))))
	if err != nil {
		r.t.Fatal(err)
	}

	r.oidc = o
}

// mustRefuse proves THIS token is refused for THIS reason: the log is
// reset first, so a reason an earlier refusal logged cannot satisfy it.
func (r *oidcRig) mustRefuse(token, reason string) {
	r.t.Helper()
	r.logs.Reset()
	_, err := r.oidc.Verify(context.Background(), token)
	if !errors.Is(err, ErrInvalidCredential) || err != ErrInvalidCredential {
		r.t.Fatalf("want exactly ErrInvalidCredential, got %v", err)
	}

	if !strings.Contains(r.logs.String(), reason) {
		r.t.Fatalf("log should carry the reason %q, got:\n%s", reason, r.logs.String())
	}
}

func (r *oidcRig) mustAccept(token string) OIDCIdentity {
	r.t.Helper()
	id, err := r.oidc.Verify(context.Background(), token)
	if err != nil {
		r.t.Fatalf("refused a good token: %v\n%s", err, r.logs.String())
	}

	return id
}

func TestOIDCAcceptsAGoodTokenAndMapsClaims(t *testing.T) {
	r := newOIDCRig(t, nil)
	tok, err := r.idp.MintUser("alice", "demo", map[string]string{"agentid": "a1", "ignored": "x"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	id := r.mustAccept(tok)
	if id.Issuer != r.srv.URL || len(id.Seats) != 1 || id.Extra["agentid"] != "a1" || len(id.Extra) != 1 {
		t.Fatalf("identity = %+v", id)
	}

	s := id.Seats[0]
	if s.Seat != "alice" || s.Tenant != "demo" || strings.Join(s.Caps, ",") != "read,write,own" || s.CapsFromRule {
		t.Fatalf("seat = %+v", s)
	}

	if want := time.Unix(r.now.Load(), 0).Add(localdevidp.DefaultTTL); !id.Expiry.Equal(want) {
		t.Fatalf("expiry %v, want %v", id.Expiry, want)
	}
}

func TestOIDCCustomClaimNames(t *testing.T) {
	r := newOIDCRig(t, func(c *OIDCIssuer) { c.Seat, c.Tenant = &OIDCRule{Claim: "uid"}, &OIDCRule{Claim: "org"} })
	tok, _ := r.idp.Token(localdevidp.Spec{Claims: map[string]any{"uid": "u1", "org": "acme"}})
	if id := r.mustAccept(tok); id.Seats[0].Seat != "u1" || id.Seats[0].Tenant != "acme" {
		t.Fatalf("identity = %+v", id)
	}
}

func TestOIDCRefusesAlgNone(t *testing.T) {
	r := newOIDCRig(t, nil)
	tok, _ := r.idp.MintAlgNone("alice", "demo")
	r.mustRefuse(tok, `alg \"none\" is not allowed`)
}

func TestOIDCRefusesHS256WithThePublicKeyAsSecret(t *testing.T) {
	r := newOIDCRig(t, nil)
	jwks, _ := json.Marshal(r.idp.JWKS())
	tok, _ := r.idp.MintHS256("alice", "demo", jwks)
	r.mustRefuse(tok, `alg \"HS256\" is not allowed`)
}

func TestOIDCRefusesAnAlgNotOnTheList(t *testing.T) {
	r := newOIDCRig(t, func(c *OIDCIssuer) { c.Algorithms = []string{"RS256"} })
	tok, _ := r.idp.MintUser("alice", "demo", nil, 0) // ES256
	r.mustRefuse(tok, `alg \"ES256\" is not allowed`)
}

func TestOIDCConfigRefusesDangerousAlgorithms(t *testing.T) {
	for _, alg := range []string{"none", "HS256", "HS512", "PS256", "ES512", ""} {
		cfg := rigIssuer("https://idp.example")
		cfg.Algorithms = []string{alg}
		_, err := NewOIDC([]OIDCIssuer{cfg})
		if err == nil || !strings.Contains(err.Error(), "is not allowed") {
			t.Fatalf("algorithm %q accepted in config", alg)
		}
	}
}

func TestOIDCKeyTypeMustFitTheAlg(t *testing.T) {
	r := newOIDCRig(t, nil)
	// An EC (P-256) key presented for an RS256 token.
	tok, _ := r.idp.Token(localdevidp.Spec{Alg: "RS256", Claims: map[string]any{"sub": "alice", "firm": "demo"}})
	r.mustRefuse(tok, "token says")

	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)

	// And with a JWK that names no alg, the key TYPE still decides.
	if _, err := fitKey(oidcKey{pub: &ecKey.PublicKey}, "RS256"); err == nil {
		t.Fatal("an EC key was fitted to RS256")
	}

	// A P-256 key cannot verify ES384.
	if _, err := fitKey(oidcKey{pub: &ecKey.PublicKey}, "ES384"); err == nil {
		t.Fatal("a P-256 key was fitted to ES384")
	}
}

func TestOIDCRefusesATamperedPayloadAndAForeignKey(t *testing.T) {
	r := newOIDCRig(t, nil)
	good, _ := r.idp.MintUser("alice", "demo", nil, 0)
	bad, err := r.idp.Tamper(good, "mallory")
	if err != nil {
		t.Fatal(err)
	}

	r.mustRefuse(bad, "signature does not verify")
	foreign, _ := r.idp.MintForeignKey("alice", "demo")
	r.mustRefuse(foreign, "signature does not verify")
}

func TestOIDCRefusesTimingViolations(t *testing.T) {
	r := newOIDCRig(t, nil)
	at := func(spec localdevidp.Spec) string { tok, _ := r.idp.Token(spec); return tok }
	base := func(over map[string]any) map[string]any {
		c := map[string]any{"sub": "alice", "firm": "demo"}
		for k, v := range over {
			c[k] = v
		}

		return c
	}

	expired, _ := r.idp.MintExpired("alice", "demo")
	r.mustRefuse(expired, "token expired")

	now := r.clock().Unix()
	r.mustRefuse(at(localdevidp.Spec{Claims: base(map[string]any{"exp": nil})}), "exp is missing")
	r.mustRefuse(at(localdevidp.Spec{Claims: base(map[string]any{"nbf": now + 3600})}), "not yet valid")
	r.mustRefuse(at(localdevidp.Spec{Claims: base(map[string]any{"iat": now + 3600})}), "iat is in the future")
	r.mustRefuse(at(localdevidp.Spec{Claims: base(map[string]any{"exp": "tomorrow"})}), "exp is missing")

	// Within the 60s leeway everything is still accepted.
	r.mustAccept(at(localdevidp.Spec{Claims: base(map[string]any{"exp": now - 30})}))
	r.mustAccept(at(localdevidp.Spec{Claims: base(map[string]any{"nbf": now + 30, "iat": now + 30})}))
}

func TestOIDCLeewayIsConfigurable(t *testing.T) {
	r := newOIDCRig(t, func(c *OIDCIssuer) { c.Leeway = "0s" })
	tok, _ := r.idp.Token(localdevidp.Spec{Claims: map[string]any{"sub": "alice", "firm": "demo", "exp": r.clock().Unix() - 1}})
	r.mustRefuse(tok, "token expired")
}

func TestOIDCAudienceAndIssuer(t *testing.T) {
	r := newOIDCRig(t, nil)
	wrongAud, _ := r.idp.MintWrongAudience("alice", "demo")
	r.mustRefuse(wrongAud, "audience mismatch")

	wrongIss, _ := r.idp.MintWrongIssuer("alice", "demo")
	r.mustRefuse(wrongIss, "is not trusted")

	// aud as an array: accepted when it holds ours, refused when not.
	in, _ := r.idp.Token(localdevidp.Spec{Claims: map[string]any{"sub": "a", "firm": "f", "aud": []string{"other", "statefs"}}})
	r.mustAccept(in)
	out, _ := r.idp.Token(localdevidp.Spec{Claims: map[string]any{"sub": "a", "firm": "f", "aud": []string{"other"}}})
	r.mustRefuse(out, "audience mismatch")
	none, _ := r.idp.Token(localdevidp.Spec{Claims: map[string]any{"sub": "a", "firm": "f", "aud": nil}})
	r.mustRefuse(none, "audience mismatch")
}

func TestOIDCSeatAndTenantClaimsMustBeUsableStrings(t *testing.T) {
	r := newOIDCRig(t, nil)
	cases := []struct {
		claims map[string]any
		reason string
	}{
		{map[string]any{"sub": nil, "firm": "demo"}, `seat rule (claim \"sub\"): the claim is missing`},
		{map[string]any{"sub": "", "firm": "demo"}, `seat rule (claim \"sub\"): produced 0 values`},
		{map[string]any{"sub": 42, "firm": "demo"}, `seat rule (claim \"sub\"): the claim is not a string`},
		{map[string]any{"sub": "a\x00b", "firm": "demo"}, `seat rule (claim \"sub\"): produced 0 values`},
		{map[string]any{"sub": []string{"a", "b"}, "firm": "demo"}, `a seat needs a prefix or a pattern`},
		{map[string]any{"sub": "alice", "firm": nil}, `tenant rule (claim \"firm\"): the claim is missing`},
		{map[string]any{"sub": "alice", "firm": ""}, `tenant rule (claim \"firm\"): no allowed tenant`},
		{map[string]any{"sub": "alice", "firm": 8741}, `tenant rule (claim \"firm\"): the claim is not a string`},
	}
	for _, c := range cases {
		tok, _ := r.idp.Token(localdevidp.Spec{Claims: c.claims})
		r.mustRefuse(tok, c.reason)
	}
}

func TestOIDCUnknownKidRefetchesAtMostOncePerThirtySeconds(t *testing.T) {
	r := newOIDCRig(t, nil)
	good, _ := r.idp.MintUser("alice", "demo", nil, 0)
	r.mustAccept(good)
	if got := r.jwksHit.Load(); got != 1 {
		t.Fatalf("first use fetched %d times", got)
	}

	// A known kid never refetches.
	r.mustAccept(good)
	if got := r.jwksHit.Load(); got != 1 {
		t.Fatalf("cached kid refetched (%d)", got)
	}

	// The IdP rotates; its new kid is unknown. Inside the window the
	// provider does NOT refetch, however many times it is asked.
	r.cur.Store(r.newIdP())
	rotated, _ := r.cur.Load().MintUser("alice", "demo", nil, 0)
	for i := 0; i < 5; i++ {
		r.mustRefuse(rotated, "refetch is rate limited")
	}

	if got := r.jwksHit.Load(); got != 1 {
		t.Fatalf("refetched inside the window (%d)", got)
	}

	// Past the window, one refetch picks the new key up.
	r.now.Add(31)
	rotated, _ = r.cur.Load().MintUser("alice", "demo", nil, 0)
	r.mustAccept(rotated)
	if got := r.jwksHit.Load(); got != 2 {
		t.Fatalf("want exactly one refetch, got %d total", got)
	}

	// And an unknown kid that stays unknown is refused after that one fetch.
	r.now.Add(31)
	unknown, _ := r.cur.Load().MintUnknownKid("alice", "demo")
	r.mustRefuse(unknown, `not in the JWKS`)
	if got := r.jwksHit.Load(); got != 3 {
		t.Fatalf("unknown kid should cost one refetch, total %d", got)
	}
}

func TestOIDCNeverFetchesAKeyNamedInTheTokenHeader(t *testing.T) {
	var trapHits atomic.Int64
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		trapHits.Add(1)
		http.NotFound(w, nil)
	}))
	t.Cleanup(trap.Close)

	r := newOIDCRig(t, nil)
	attacker, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	hdr := map[string]any{
		"jku": trap.URL + "/jwks.json", "x5u": trap.URL + "/cert.pem", "x5c": []string{"AAAA"},
		"jwk": map[string]any{"kty": "EC", "crv": "P-256",
			"x": base64.RawURLEncoding.EncodeToString(attacker.X.Bytes()),
			"y": base64.RawURLEncoding.EncodeToString(attacker.Y.Bytes())},
	}
	claims := map[string]any{"sub": "alice", "firm": "demo"}

	// Signed by the attacker's key, which the header offers: refused.
	forged, _ := r.idp.Token(localdevidp.Spec{Claims: claims, Header: hdr, Key: attacker})
	r.mustRefuse(forged, "signature does not verify")

	// Signed by the real key with the same headers: accepted, headers ignored.
	r.mustAccept(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims, Header: hdr})))
	if trapHits.Load() != 0 {
		t.Fatalf("the provider fetched a URL named in a token header (%d hits)", trapHits.Load())
	}

	// crit is refused: the provider understands no critical extension.
	r.mustRefuse(mustTok(r.idp.Token(localdevidp.Spec{Claims: claims, Header: map[string]any{"crit": []string{"exp"}}})), "crit header")
}

func mustTok(tok string, err error) string {
	if err != nil {
		panic(err)
	}

	return tok
}

func TestOIDCRefusesMalformedTokens(t *testing.T) {
	r := newOIDCRig(t, nil)
	for _, tok := range []string{"", "a.b", "a.b.c.d", "!!.!!.!!", strings.Repeat("a", OIDCMaxTokenLen+1)} {
		if _, err := r.oidc.Verify(context.Background(), tok); err != ErrInvalidCredential {
			t.Fatalf("%q: %v", tok, err)
		}
	}
}

func TestOIDCRequiresHTTPSUnlessAllowed(t *testing.T) {
	cfg := rigIssuer("http://idp.example")
	cfg.AllowInsecureHTTP = false
	if _, err := NewOIDC([]OIDCIssuer{cfg}); err == nil || !strings.Contains(err.Error(), "must be https") {
		t.Fatalf("http issuer accepted without allow_insecure_http: %v", err)
	}

	cfg = rigIssuer("https://idp.example")
	cfg.AllowInsecureHTTP, cfg.JWKSURL = false, "http://idp.example/jwks"
	if _, err := NewOIDC([]OIDCIssuer{cfg}); err == nil || !strings.Contains(err.Error(), "jwks_url") {
		t.Fatalf("http jwks_url accepted without allow_insecure_http: %v", err)
	}

	if _, err := NewOIDC([]OIDCIssuer{rigIssuer("http://idp.example")}); err != nil {
		t.Fatalf("flagged http issuer refused: %v", err)
	}
}

// A discovery document may not point the JWKS at plain http either.
func TestOIDCDiscoveredJWKSURIMustBeHTTPSToo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write([]byte(`{"issuer":"https://idp.example","jwks_uri":"http://idp.example/jwks"}`))
	}))
	t.Cleanup(srv.Close)

	// An https issuer whose discovery is served by the test server: point
	// the HTTP client's transport at it.
	client := &http.Client{Transport: rewriteTo(srv.URL)}
	var logs bytes.Buffer
	cfg := rigIssuer("https://idp.example")
	cfg.AllowInsecureHTTP = false
	o, err := NewOIDC([]OIDCIssuer{cfg}, WithOIDCHTTPClient(client), WithOIDCLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	if err != nil {
		t.Fatal(err)
	}

	idp, _ := localdevidp.New("https://idp.example", "statefs", nil)
	tok, _ := idp.Token(localdevidp.Spec{Claims: map[string]any{"sub": "alice", "firm": "demo", LocalDevelopmentClaim: nil}})
	if _, err := o.Verify(context.Background(), tok); err != ErrInvalidCredential || !strings.Contains(logs.String(), "discovered jwks_uri") {
		t.Fatalf("err=%v log=%s", err, logs.String())
	}
}

// Finding 8: the discovery document must name the configured issuer
// exactly; a document naming another, or none, is refused.
func TestOIDCDiscoveryMustNameTheConfiguredIssuer(t *testing.T) {
	for name, doc := range map[string]string{
		"another": `{"issuer":"https://evil.example","jwks_uri":"https://idp.example/jwks"}`,
		"none":    `{"jwks_uri":"https://idp.example/jwks"}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(doc)) }))
		var logs bytes.Buffer
		cfg := rigIssuer("https://idp.example")
		cfg.AllowInsecureHTTP = false
		o, err := NewOIDC([]OIDCIssuer{cfg}, WithOIDCHTTPClient(&http.Client{Transport: rewriteTo(srv.URL)}),
			WithOIDCLogger(slog.New(slog.NewTextHandler(&logs, nil))))
		if err != nil {
			t.Fatal(err)
		}

		idp, _ := localdevidp.New("https://idp.example", "statefs", nil)
		tok, _ := idp.Token(localdevidp.Spec{Claims: map[string]any{"sub": "alice", "firm": "demo", LocalDevelopmentClaim: nil}})
		if _, err := o.Verify(context.Background(), tok); err != ErrInvalidCredential || !strings.Contains(logs.String(), "discovery document names issuer") {
			t.Fatalf("%s: err=%v log=%s", name, err, logs.String())
		}

		srv.Close()
	}
}

// rewriteTo sends every request to base, whatever URL it names.
type rewriteTo string

func (b rewriteTo) RoundTrip(r *http.Request) (*http.Response, error) {
	u, _ := url.Parse(string(b))
	r2 := r.Clone(r.Context())
	r2.URL.Scheme, r2.URL.Host = u.Scheme, u.Host
	return http.DefaultTransport.RoundTrip(r2)
}

func TestOIDCJWKSFetchLimits(t *testing.T) {
	// A response over 1 MiB is refused.
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[],"pad":"` + strings.Repeat("a", 2<<20) + `"}`))
	}))
	t.Cleanup(big.Close)

	// A redirect is not followed.
	var landed atomic.Int64
	landing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { landed.Add(1) }))
	t.Cleanup(landing.Close)
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, landing.URL, http.StatusFound)
	}))
	t.Cleanup(redir.Close)

	idp, _ := localdevidp.New("https://idp.example", "statefs", nil)
	tok, _ := idp.MintUser("alice", "demo", nil, 0)
	for name, jwks := range map[string]string{"cap": big.URL, "redirect": redir.URL} {
		var logs bytes.Buffer
		cfg := rigIssuer("https://idp.example")
		cfg.JWKSURL = jwks
		o, err := NewOIDC([]OIDCIssuer{cfg}, WithOIDCLogger(slog.New(slog.NewTextHandler(&logs, nil))))
		if err != nil {
			t.Fatal(err)
		}

		if _, err := o.Verify(context.Background(), tok); err != ErrInvalidCredential {
			t.Fatalf("%s: %v", name, err)
		}

		if !strings.Contains(logs.String(), "jwks fetch") {
			t.Fatalf("%s: reason not logged: %s", name, logs.String())
		}
	}

	if landed.Load() != 0 {
		t.Fatal("a JWKS redirect was followed")
	}
}

func TestOIDCJWKSFetchTimesOut(t *testing.T) {
	release := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(hang.Close)
	t.Cleanup(func() { close(release) })

	var logs bytes.Buffer
	cfg := rigIssuer("https://idp.example")
	cfg.JWKSURL = hang.URL
	o, err := NewOIDC([]OIDCIssuer{cfg}, WithOIDCLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	if err != nil {
		t.Fatal(err)
	}

	if o.fetchTimeout != 5*time.Second || o.client.Timeout != 5*time.Second {
		t.Fatalf("fetch timeout = %v / %v, want 5s", o.fetchTimeout, o.client.Timeout)
	}

	// Shortened so the test does not wait the real five seconds.
	o.fetchTimeout, o.client.Timeout = 50*time.Millisecond, 50*time.Millisecond
	idp, _ := localdevidp.New("https://idp.example", "statefs", nil)
	tok, _ := idp.MintUser("alice", "demo", nil, 0)
	start := time.Now()
	if _, err := o.Verify(context.Background(), tok); err != ErrInvalidCredential {
		t.Fatalf("hung JWKS: %v", err)
	}

	if took := time.Since(start); took > 2*time.Second || !strings.Contains(logs.String(), "jwks fetch") {
		t.Fatalf("took %v, log %s", took, logs.String())
	}
}

// ── RSA ─────────────────────────────────────────────────────────────────

func TestOIDCVerifiesRS256FromAJWKS(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	srv := serveJWKS(t, rsaJWK("rsa1", "RS256", &key.PublicKey))
	cfg := rigIssuer(srv.URL)
	cfg.JWKSURL, cfg.Algorithms = srv.URL+"/keys", []string{"RS256", "RS384"}
	o, err := NewOIDC([]OIDCIssuer{cfg})
	if err != nil {
		t.Fatal(err)
	}

	claims := stdClaims(srv.URL)
	if id, err := o.Verify(context.Background(), signJWT(t, "RS256", key, "rsa1", claims)); err != nil || id.Seats[0].Seat != "alice" {
		t.Fatalf("RS256: %+v %v", id, err)
	}

	// The JWK says RS256; a token claiming RS384 with it is refused.
	if _, err := o.Verify(context.Background(), signJWT(t, "RS384", key, "rsa1", claims)); err != ErrInvalidCredential {
		t.Fatalf("alg/JWK alg mismatch accepted: %v", err)
	}
}

// Finding 11: the algorithms past the two defaults verify end to end.
func TestOIDCVerifiesES384AndRS512(t *testing.T) {
	ec384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	srv := serveJWKS(t, ecJWK("ec384", "ES384", &ec384.PublicKey), rsaJWK("rs512", "RS512", &rsaKey.PublicKey))
	cfg := rigIssuer(srv.URL)
	cfg.JWKSURL, cfg.Algorithms = srv.URL+"/keys", []string{"ES384", "RS512"}
	o, err := NewOIDC([]OIDCIssuer{cfg})
	if err != nil {
		t.Fatal(err)
	}

	claims := stdClaims(srv.URL)
	for alg, tok := range map[string]string{
		"ES384": signJWT(t, "ES384", ec384, "ec384", claims),
		"RS512": signJWT(t, "RS512", rsaKey, "rs512", claims),
	} {
		if id, err := o.Verify(context.Background(), tok); err != nil || id.Seats[0].Tenant != "demo" {
			t.Fatalf("%s: %+v %v", alg, id, err)
		}
	}

	// A token may not borrow another key's kid: the JWK names RS512.
	if _, err := o.Verify(context.Background(), signJWT(t, "ES384", ec384, "rs512", claims)); err != ErrInvalidCredential {
		t.Fatalf("an EC token named the RSA key: %v", err)
	}
}

func stdClaims(issuer string) map[string]any {
	return map[string]any{"iss": issuer, "aud": "statefs", "sub": "alice", "firm": "demo", "exp": time.Now().Add(time.Hour).Unix()}
}

// serveJWKS serves keys at /keys.
func serveJWKS(t *testing.T, keys ...map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func rsaJWK(kid, alg string, pub *rsa.PublicKey) map[string]any {
	return map[string]any{"kty": "RSA", "kid": kid, "use": "sig", "alg": alg,
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())}
}

func ecJWK(kid, alg string, pub *ecdsa.PublicKey) map[string]any {
	size := (pub.Curve.Params().BitSize + 7) / 8
	x, y := make([]byte, size), make([]byte, size)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)
	return map[string]any{"kty": "EC", "kid": kid, "use": "sig", "alg": alg, "crv": pub.Curve.Params().Name,
		"x": base64.RawURLEncoding.EncodeToString(x), "y": base64.RawURLEncoding.EncodeToString(y)}
}

// signJWT signs claims with an RSA (RS*) or EC (ES*) key.
func signJWT(t *testing.T, alg string, key crypto.Signer, kid string, claims map[string]any) string {
	t.Helper()
	hb, _ := json.Marshal(map[string]any{"alg": alg, "kid": kid})
	pb, _ := json.Marshal(claims)
	signing := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(pb)
	h, digest := hashFor(alg, []byte(signing))
	var sig []byte
	switch k := key.(type) {
	case *rsa.PrivateKey:
		var err error
		if sig, err = rsa.SignPKCS1v15(rand.Reader, k, h, digest); err != nil {
			t.Fatal(err)
		}
	case *ecdsa.PrivateKey:
		r, s, err := ecdsa.Sign(rand.Reader, k, digest)
		if err != nil {
			t.Fatal(err)
		}

		size := (k.Curve.Params().BitSize + 7) / 8
		sig = make([]byte, 2*size)
		r.FillBytes(sig[:size])
		s.FillBytes(sig[size:])
	}

	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestOIDCRefusesAnUndersizedRSAKey(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 1024)
	_, err := parseJWKS([]byte(`{"keys":[{"kty":"RSA","kid":"k","n":"` + base64.RawURLEncoding.EncodeToString(key.N.Bytes()) + `","e":"AQAB"}]}`))
	if err == nil {
		t.Fatal("a 1024-bit RSA key was accepted")
	}
}

// ── the local-development IdP through the real validator ───────────────

func TestLocalDevIdPDiscoveryJWKSAndTokenRoundTrip(t *testing.T) {
	var cur atomic.Pointer[localdevidp.IdP]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cur.Load().Handler().ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	idp, err := localdevidp.New(srv.URL, "statefs", nil)
	if err != nil {
		t.Fatal(err)
	}

	idp.Seed = map[string]localdevidp.SeedUser{"alice": {User: "alice", Firm: "demo", Claims: map[string]string{"agentid": "a1"}}}
	idp.AllowMint = true // the mint form is off unless asked for
	cur.Store(idp)

	// jwks_url is left empty: the provider must DISCOVER it.
	o, err := NewOIDC([]OIDCIssuer{rigIssuer(srv.URL)})
	if err != nil {
		t.Fatal(err)
	}

	post := func(form url.Values) string {
		resp, err := http.PostForm(srv.URL+"/token", form)
		if err != nil {
			t.Fatal(err)
		}

		defer resp.Body.Close()
		var out struct {
			IDToken string `json:"id_token"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("token endpoint: %d %v", resp.StatusCode, err)
		}

		return out.IDToken
	}

	id, err := o.Verify(context.Background(), post(url.Values{"name": {"alice"}}))
	if err != nil || id.Seats[0].Seat != "alice" || id.Seats[0].Tenant != "demo" || id.Extra["agentid"] != "a1" {
		t.Fatalf("seeded: %+v %v", id, err)
	}

	id, err = o.Verify(context.Background(), post(url.Values{"user": {"bob"}, "firm": {"acme"}, "claim.agentid": {"z9"}, "ttl": {"60"}}))
	if err != nil || id.Seats[0].Seat != "bob" || id.Seats[0].Tenant != "acme" || id.Extra["agentid"] != "z9" {
		t.Fatalf("explicit: %+v %v", id, err)
	}

	// Explicit fields win over the seed.
	id, _ = o.Verify(context.Background(), post(url.Values{"name": {"alice"}, "firm": {"other"}}))
	if id.Seats[0].Tenant != "other" || id.Seats[0].Seat != "alice" {
		t.Fatalf("override: %+v", id)
	}

	resp, _ := http.PostForm(srv.URL+"/token", url.Values{"firm": {"acme"}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing user: %d", resp.StatusCode)
	}

	if resp.Header.Get("X-Local-Development-Only") == "" {
		t.Fatal("responses must say they are for local development only")
	}

	// An extra claim may not replace one the provider sets itself.
	for _, reserved := range []string{"iss", "aud", "exp", "sub", "firm", "scope", "groups", LocalDevelopmentClaim} {
		resp, _ := http.PostForm(srv.URL+"/token", url.Values{"user": {"bob"}, "firm": {"acme"}, "claim." + reserved: {"x"}})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("claim.%s: %d, want 400", reserved, resp.StatusCode)
		}
	}

	// The discovery document says what this provider is.
	resp, err = http.Get(srv.URL + "/.well-known/openid-configuration")
	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()
	var doc map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil || doc["local_development_only"] != true || doc["jwks_uri"] != srv.URL+"/jwks.json" {
		t.Fatalf("discovery: %v %v", doc, err)
	}
}

// A native CLI client (parley) signing in through the device grant, then
// refreshing: both id_tokens carry aud [parley, statefs] and verify under
// the demo's trust (audience statefs, the scopes rule), as the same seat.
func TestLocalDevIdPNativeDeviceAndRefreshThroughTheValidator(t *testing.T) {
	var cur atomic.Pointer[localdevidp.IdP]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cur.Load().Handler().ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	idp, err := localdevidp.New(srv.URL, "statefs", nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := idp.RegisterClient(localdevidp.Client{ID: "parley", Native: true}); err != nil {
		t.Fatal(err)
	}

	// Only a registered user signs in; this one's row carries the demo
	// seat scope (as the kind demo's seeded drill user does).
	if idp.Users, err = localdevidp.OpenStore(filepath.Join(t.TempDir(), "users.db")); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { idp.Users.Close() })
	alice := localdevidp.User{Username: "alice", Email: "alice@example.test", Scope: "openid statefs:demo:alice:active", Origin: localdevidp.OriginCLI}
	if err := idp.Users.Create(context.Background(), alice, "pw-alice-1"); err != nil {
		t.Fatal(err)
	}

	cur.Store(idp)
	// The CLI's token says aud [parley, statefs] with azp parley, so the
	// directory registers both audiences; with statefs alone it is refused
	// (azp names an unregistered client), which the end of the test pins.
	o, err := NewOIDC([]OIDCIssuer{{Issuer: srv.URL, Audiences: []string{"statefs", "parley"}, AllowInsecureHTTP: true, Tenants: []string{"demo"},
		Scopes: &OIDCRule{Claim: "scope", Pattern: "statefs:{tenant}:{seat}:active"}}})
	if err != nil {
		t.Fatal(err)
	}

	consoleOnly, err := NewOIDC([]OIDCIssuer{{Issuer: srv.URL, Audience: "statefs", AllowInsecureHTTP: true, Tenants: []string{"demo"},
		Scopes: &OIDCRule{Claim: "scope", Pattern: "statefs:{tenant}:{seat}:active"}}})
	if err != nil {
		t.Fatal(err)
	}

	post := func(path string, form url.Values) map[string]any {
		resp, err := http.PostForm(srv.URL+path, form)
		if err != nil {
			t.Fatal(err)
		}

		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}

		return out
	}

	start := post("/device_authorization", url.Values{"client_id": {"parley"}, "scope": {"openid offline_access"}})
	resp, err := http.PostForm(srv.URL+"/device", url.Values{"user_code": {start["user_code"].(string)}, "username": {"alice"}, "password": {"pw-alice-1"}, "action": {"approve"}})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("approve: %v %v", resp, err)
	}

	resp.Body.Close()
	tok := post("/token", url.Values{"grant_type": {localdevidp.DeviceGrantType}, "device_code": {start["device_code"].(string)}, "client_id": {"parley"}})
	first, err := o.Check(context.Background(), tok["id_token"].(string))
	if err != nil || len(first.Seats) != 1 || first.Seats[0].Tenant != "demo" || first.Seats[0].Seat != "alice" {
		t.Fatalf("device id_token: %+v %v", first, err)
	}

	again := post("/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}, "client_id": {"parley"}})
	second, err := o.Check(context.Background(), again["id_token"].(string))
	if err != nil || len(second.Seats) != 1 || second.Seats[0].Tenant != "demo" || second.Seats[0].Seat != "alice" {
		t.Fatalf("refreshed id_token: %+v %v", second, err)
	}

	if _, err := consoleOnly.Check(context.Background(), again["id_token"].(string)); err == nil || !strings.Contains(err.Error(), "azp") {
		t.Fatalf("a CLI token at a directory registering only the console: %v, want the azp refusal", err)
	}
}

// ── bindings ────────────────────────────────────────────────────────────

func TestBindingMaterialIsCanonical(t *testing.T) {
	a := BindingMaterial(map[string]string{"tenant": "demo", "iss": "https://i", "user": "a&b"})
	if want := `{"iss":"https://i","tenant":"demo","user":"a&b"}`; a != want {
		t.Fatalf("material = %s, want %s", a, want)
	}
}

func TestOIDCIdentityBindingsEnumerateEverySubset(t *testing.T) {
	id := OIDCIdentity{Issuer: "https://i", Extra: map[string]string{"agentid": "a1"}}
	seat := OIDCSeat{Tenant: "demo", Seat: "alice"}
	got := id.Bindings(seat)
	if len(got) != 7 { // non-empty subsets of {seat, tenant, agentid}
		t.Fatalf("%d bindings", len(got))
	}

	sizes := map[int]int{}
	seen := map[string]bool{}
	for _, b := range got {
		sizes[b.Size]++
		seen[b.Material] = true
	}

	if len(seen) != 7 || sizes[2] != 3 || sizes[3] != 3 || sizes[4] != 1 {
		t.Fatalf("sizes %v, distinct %d", sizes, len(seen))
	}

	if want := `{"iss":"https://i","seat":"alice","tenant":"demo"}`; id.DefaultBinding(seat) != want || !seen[want] {
		t.Fatalf("default binding %s", id.DefaultBinding(seat))
	}
}
