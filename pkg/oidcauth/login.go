package oidcauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"
)

// Errors a login can end with, besides transport and provider errors.
var (
	// ErrDenied is the person (or the provider) declining the sign-in.
	ErrDenied = errors.New("oidcauth: sign-in was denied")

	// ErrExpired is a device code that ran out before it was approved.
	ErrExpired = errors.New("oidcauth: the sign-in code expired before it was approved")
)

// Identity is who a login signed in as. It never carries a token.
type Identity struct {
	Issuer  string
	Subject string
	Expiry  time.Time
}

// Login runs the configured flow and stores the sign-in. It needs a
// person: the browser for pkce_loopback, or a second device for device.
// It never runs from `auth id-token`. It ends by the caller's context or
// the login timeout (DefaultLoginTimeout unless WithLoginTimeout), so the
// loopback listener never outlives it.
func (c *Client) Login(ctx context.Context) (Identity, error) {
	if c.loginTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.loginTimeout)
		defer cancel()
	}

	p, err := c.discover(ctx)
	if err != nil {
		return Identity{}, err
	}

	switch c.cfg.flow() {
	case FlowDevice:
		return c.loginDevice(ctx, p)
	default:
		return c.loginCode(ctx, p)
	}
}

// callbackPath is where the loopback listener takes the redirect.
const callbackPath = "/callback"

// callback is what the browser brought back to the listener, with the
// two channels that let the browser's page show the real outcome: login
// sends its verdict on reply once the code is redeemed and the id_token
// checked, and the handler closes done once the page is written.
type callback struct {
	code  string
	err   error
	reply chan error
	done  chan struct{}
}

// pageWriteGrace is how long login waits for the browser's page to be
// written before it closes the listener.
const pageWriteGrace = 2 * time.Second

// loginCode is the authorization code flow with PKCE S256 and a loopback
// redirect (RFC 7636, RFC 8252 §7.3).
func (c *Client) loginCode(ctx context.Context, p *Provider) (Identity, error) {
	if p.AuthorizationEndpoint == "" {
		return Identity{}, errors.New("oidcauth: the provider has no authorization_endpoint; use flow device")
	}

	if !p.supportsS256() {
		return Identity{}, errors.New("oidcauth: the provider does not support PKCE S256")
	}

	verifier, state, nonce := randomToken(), randomToken(), randomToken()
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(c.cfg.RedirectPort)))
	if err != nil {
		return Identity{}, fmt.Errorf("oidcauth: loopback listener: %v", err)
	}
	defer ln.Close()

	redirectURI := fmt.Sprintf("http://127.0.0.1:%d%s", ln.Addr().(*net.TCPAddr).Port, callbackPath)
	got := make(chan callback, 1)
	srv := &http.Server{Handler: callbackHandler(state, c.app, got), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	defer srv.Close()

	authURL, err := authorizeURL(p.AuthorizationEndpoint, url.Values{
		"response_type":         {"code"},
		"client_id":             {c.cfg.ClientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {c.cfg.scope()},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {s256(verifier)},
		"code_challenge_method": {"S256"},
	})
	if err != nil {
		return Identity{}, err
	}

	fmt.Fprintf(c.prompt, "Opening your browser to sign in to %s.\nIf it does not open, visit:\n\n  %s\n\n", p.Issuer, authURL)
	c.showPrompt(SignInPrompt{Issuer: p.Issuer, URL: authURL})
	if c.open != nil {
		if err := c.open(authURL); err != nil {
			fmt.Fprintln(c.prompt, "(could not open a browser; use the link above)")
		}
	}

	var cb callback
	select {
	case <-ctx.Done():
		return Identity{}, fmt.Errorf("oidcauth: waiting for the browser: %w", ctx.Err())
	case cb = <-got:
	}

	id, err := c.redeem(ctx, p, cb, redirectURI, verifier, nonce)
	cb.reply <- err
	select {
	case <-cb.done:
	case <-time.After(pageWriteGrace):
	}

	return id, err
}

// redeem trades the callback's code for tokens and stores the sign-in.
func (c *Client) redeem(ctx context.Context, p *Provider, cb callback, redirectURI, verifier, nonce string) (Identity, error) {
	if cb.err != nil {
		return Identity{}, cb.err
	}

	var tr tokenResponse
	err := c.postForm(ctx, p.TokenEndpoint, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {cb.code},
		"redirect_uri":  {redirectURI},
		"client_id":     {c.cfg.ClientID},
		"code_verifier": {verifier},
	}, &tr)
	if err != nil {
		return Identity{}, err
	}

	return c.finishLogin(ctx, p, tr, nonce)
}

// callbackHandler answers the browser's redirect. A request whose state
// is not this login's (a stale tab, or any web page poking a fixed
// redirect_port) gets a 400 and is otherwise ignored: the login keeps
// waiting for the real one. The first request with the right state
// decides the login; its page (titled with the tool's name) says "signed in" only after the code is
// redeemed and the id_token passed its checks.
func callbackHandler(state, app string, got chan<- callback) http.Handler {
	title := html.EscapeString(app)
	var claimed atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+callbackPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		cb, ok := readCallback(r.URL.Query(), state)
		if !ok {
			http.Error(w, "this link is not for the sign-in in progress", http.StatusBadRequest)
			return
		}

		if !claimed.CompareAndSwap(false, true) {
			http.Error(w, "this sign-in is already finished", http.StatusGone)
			return
		}

		cb.reply, cb.done = make(chan error, 1), make(chan struct{})
		defer close(cb.done)
		got <- cb // buffered, and only one request ever claims it

		var verdict error
		select {
		case verdict = <-cb.reply:
		case <-r.Context().Done():
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if verdict != nil {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, "<!doctype html><title>%s</title><p>Sign-in failed; see the terminal. You can close this tab.</p>", title)
		} else {
			fmt.Fprintf(w, "<!doctype html><title>%s</title><p>Signed in. You can close this tab and return to the terminal.</p>", title)
		}

		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	})

	return mux
}

// readCallback checks the redirect's state (ok = it is this login's), then
// reads its code or its OAuth error.
func readCallback(q url.Values, state string) (cb callback, ok bool) {
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
		return callback{}, false
	}

	if e := q.Get("error"); e != "" {
		te := &TokenError{Code: cleanProviderText(e, maxErrorCode), Description: cleanProviderText(q.Get("error_description"), maxErrorDescription)}
		if e == "access_denied" {
			return callback{err: fmt.Errorf("%w: %v", ErrDenied, te)}, true
		}

		return callback{err: te}, true
	}

	code := q.Get("code")
	if code == "" {
		return callback{err: errors.New("oidcauth: callback carried no code")}, true
	}

	return callback{code: code}, true
}

// authorizeURL adds params to the provider's authorization endpoint,
// keeping any query it already has.
func authorizeURL(endpoint string, params url.Values) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("oidcauth: authorization_endpoint: %v", err)
	}

	q := u.Query()
	for k, v := range params {
		q[k] = v
	}

	u.RawQuery = q.Encode()
	return u.String(), nil
}

// deviceAuthorization is the device authorization response (RFC 8628 §3.2).
type deviceAuthorization struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
	ExpiresIn               int64  `json:"expires_in"`
	Interval                int64  `json:"interval,omitempty"`
}

// deviceGrantType is RFC 8628's grant_type for polling.
const deviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"

// defaultDeviceInterval is RFC 8628 §3.2's default polling interval.
const defaultDeviceInterval = 5 * time.Second

// slowDownStep is how much each slow_down adds to the interval (§3.5).
const slowDownStep = 5 * time.Second

// maxDeviceInterval caps the backoff after transport errors and 5xx.
const maxDeviceInterval = time.Minute

// loginDevice is the device authorization grant (RFC 8628): show the user
// code and the verification URI, then poll the token endpoint until the
// person approves, declines, or the code expires.
func (c *Client) loginDevice(ctx context.Context, p *Provider) (Identity, error) {
	if p.DeviceAuthorizationEndpoint == "" {
		return Identity{}, errors.New("oidcauth: the provider has no device_authorization_endpoint; use flow pkce_loopback")
	}

	var da deviceAuthorization
	err := c.postForm(ctx, p.DeviceAuthorizationEndpoint, url.Values{
		"client_id": {c.cfg.ClientID},
		"scope":     {c.cfg.scope()},
	}, &da)
	if err != nil {
		return Identity{}, err
	}

	if da.DeviceCode == "" || da.UserCode == "" || da.VerificationURI == "" || da.ExpiresIn <= 0 {
		return Identity{}, errors.New("oidcauth: the device authorization response is incomplete")
	}

	fmt.Fprintf(c.prompt, "To sign in to %s, open\n\n  %s\n\nand enter the code\n\n  %s\n\n", p.Issuer, da.VerificationURI, da.UserCode)
	if da.VerificationURIComplete != "" {
		fmt.Fprintf(c.prompt, "(or open %s)\n\n", da.VerificationURIComplete)
	}

	c.showPrompt(SignInPrompt{
		Issuer: p.Issuer, URL: da.VerificationURI, URLComplete: da.VerificationURIComplete, UserCode: da.UserCode,
		Expires: c.now().Add(time.Duration(da.ExpiresIn) * time.Second),
	})
	fmt.Fprintln(c.prompt, "Waiting for approval...")
	tr, err := c.pollDevice(ctx, p, da)
	if err != nil {
		return Identity{}, err
	}

	return c.finishLogin(ctx, p, tr, "")
}

// pollDevice polls at the provider's interval, adding slowDownStep on each
// slow_down, until a token, a refusal, or the code's expiry.
func (c *Client) pollDevice(ctx context.Context, p *Provider, da deviceAuthorization) (tokenResponse, error) {
	interval := defaultDeviceInterval
	if da.Interval > 0 {
		interval = time.Duration(da.Interval) * time.Second
	}

	deadline := c.now().Add(time.Duration(da.ExpiresIn) * time.Second)
	for {
		if err := c.sleep(ctx, interval); err != nil {
			return tokenResponse{}, fmt.Errorf("oidcauth: waiting for approval: %w", err)
		}

		if !c.now().Before(deadline) {
			return tokenResponse{}, ErrExpired
		}

		var tr tokenResponse
		err := c.postForm(ctx, p.TokenEndpoint, url.Values{
			"grant_type":  {deviceGrantType},
			"device_code": {da.DeviceCode},
			"client_id":   {c.cfg.ClientID},
		}, &tr)
		if err == nil {
			return tr, nil
		}

		if ctx.Err() != nil {
			return tokenResponse{}, fmt.Errorf("oidcauth: waiting for approval: %w", ctx.Err())
		}

		// RFC 8628 §3.5: on a connection problem, poll less often and keep
		// going; the code's expiry is still the bound.
		if serverTrouble(err) {
			interval = min(interval*2, maxDeviceInterval)
			continue
		}

		var te *TokenError
		if !errors.As(err, &te) {
			return tokenResponse{}, err
		}

		switch te.Code {
		case "authorization_pending":
			continue
		case "slow_down":
			interval += slowDownStep
			continue
		case "access_denied":
			return tokenResponse{}, fmt.Errorf("%w: %v", ErrDenied, te)
		case "expired_token":
			return tokenResponse{}, ErrExpired
		default:
			return tokenResponse{}, te
		}
	}
}

// finishLogin checks the id_token and stores the sign-in, under the
// refresh lock so a refresh in flight cannot clear or overwrite it. nonce
// is the one the code flow sent ("" for the device grant, which has none).
func (c *Client) finishLogin(ctx context.Context, p *Provider, tr tokenResponse, nonce string) (Identity, error) {
	if tr.IDToken == "" {
		return Identity{}, errors.New("oidcauth: the provider returned no id_token (is \"openid\" in its allowed scopes?)")
	}

	cl, err := checkClaims(tr.IDToken, expectation{issuer: p.Issuer, clientID: c.cfg.ClientID, nonce: nonce, now: c.now()})
	if err != nil {
		return Identity{}, err
	}

	lock, err := c.lock(ctx)
	if err != nil {
		return Identity{}, err
	}
	defer lock.Close()

	err = c.store.save(tokens{
		Issuer:        p.Issuer,
		ClientID:      c.cfg.ClientID,
		Subject:       cl.Subject,
		IDToken:       tr.IDToken,
		RefreshToken:  tr.RefreshToken,
		Expiry:        cl.Expiry,
		Nonce:         nonce,
		TokenEndpoint: p.TokenEndpoint,
	})
	if err != nil {
		return Identity{}, err
	}

	if tr.RefreshToken == "" {
		fmt.Fprintln(c.prompt, "Note: the provider issued no refresh token, so this sign-in ends when its id_token expires (try adding the offline_access scope).")
	}

	return Identity{Issuer: p.Issuer, Subject: cl.Subject, Expiry: time.Unix(cl.Expiry, 0)}, nil
}

// randomToken is 32 random bytes, base64url: a PKCE verifier (43 chars, in
// RFC 7636's alphabet), a state, or a nonce.
func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("oidcauth: no randomness: " + err.Error()) // crypto/rand never fails on supported platforms
	}

	return base64.RawURLEncoding.EncodeToString(b)
}

// s256 is the PKCE S256 challenge of a verifier.
func s256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
