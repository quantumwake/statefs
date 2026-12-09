package oidcauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// RefreshSkew is how long before the id_token's exp it is treated as
// stale. A token handed to the directory must still be good when the
// directory checks it, and the acting token minted from it lives no longer.
const RefreshSkew = 60 * time.Second

// ErrSignInRequired means there is no usable sign-in: none was ever made,
// the person signed out, or the provider refused the refresh token
// (invalid_grant: expired, revoked, or reused). Run the login again.
var ErrSignInRequired = errors.New("oidcauth: sign in again")

// Opener shows the person a URL, normally by opening their browser. An
// error means it could not; the URL is printed either way.
type Opener func(url string) error

// Client is one context's OIDC sign-in: its config, its token store, and
// the transport every request goes through.
type Client struct {
	cfg          Config
	store        store
	http         *http.Client // discovery
	post         *http.Client // token, device and revocation POSTs: never follows a redirect
	open         Opener
	prompt       io.Writer
	show         func(SignInPrompt) // a UI's view of the prompt (WithSignInPrompt); nil = the prompt text only
	now          func() time.Time
	sleep        func(context.Context, time.Duration) error
	loginTimeout time.Duration
	app          string // the tool's name, for the pages and messages a person sees (WithAppName)

	// pinned: c.http dials names under .localhost at loopback whatever
	// DNS says. The default client does; a client given WithHTTPClient
	// does only when the caller says so (WithLoopbackPinned). Without it a
	// plain-http .localhost issuer is refused: macOS sends those names to
	// DNS, and the refresh token would go in clear text to whatever answers.
	pinned bool
}

// DefaultLoginTimeout bounds one Login, so a caller that never cancels
// cannot keep the loopback listener (or the device poll) alive forever.
const DefaultLoginTimeout = 10 * time.Minute

// Option adjusts a Client.
type Option func(*Client)

// WithHTTPClient sends every request through hc. A caller with a network
// fence passes its fenced client here, with WithLoopbackPinned.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) { c.http, c.pinned = hc, false }
}

// WithLoopbackPinned says the client given WithHTTPClient dials every name
// under .localhost at 127.0.0.1 and never asks DNS for one (pkg/netfence
// does, under every policy). Give it after WithHTTPClient.
func WithLoopbackPinned() Option { return func(c *Client) { c.pinned = true } }

// WithOpener replaces the system browser opener (tests follow the URL
// themselves; a headless host can pass one that always fails).
func WithOpener(o Opener) Option { return func(c *Client) { c.open = o } }

// WithPrompt is where login speaks to the person (default stderr). Nothing
// secret is ever written to it.
func WithPrompt(w io.Writer) Option { return func(c *Client) { c.prompt = w } }

// SignInPrompt is what a person needs to approve a sign-in in progress,
// as data, for a UI that draws it itself (the TUI) rather than printing
// the prompt text. It never carries a token, a device code or a PKCE
// verifier: only what is safe to show on a screen.
type SignInPrompt struct {
	Issuer      string
	URL         string    // where to go: the device verification URI, or the browser sign-in link
	URLComplete string    // device: the verification URI with the code in it, when the provider gives one
	UserCode    string    // device: the code to enter there; "" for the browser flow
	Expires     time.Time // device: when the code stops working; zero for the browser flow
}

// WithSignInPrompt hands the prompt to show as data, as well as writing
// it to the prompt writer: once the device code is issued (device flow),
// or just before the browser is opened (pkce_loopback).
func WithSignInPrompt(show func(SignInPrompt)) Option { return func(c *Client) { c.show = show } }

// showPrompt hands p to the WithSignInPrompt callback, when there is one.
func (c *Client) showPrompt(p SignInPrompt) {
	if c.show == nil {
		return
	}

	c.show(p)
}

// DefaultAppName is the tool's name when the caller gives none.
const DefaultAppName = "statefs"

// WithAppName names the tool in what a person sees: the browser page at
// the end of the code flow. parley passes "parley".
func WithAppName(name string) Option {
	return func(c *Client) {
		if name != "" {
			c.app = name
		}
	}
}

// WithLoginTimeout replaces DefaultLoginTimeout.
func WithLoginTimeout(d time.Duration) Option { return func(c *Client) { c.loginTimeout = d } }

// WithClock replaces time.Now.
func WithClock(now func() time.Time) Option { return func(c *Client) { c.now = now } }

// New makes the Client for one context. stateDir is the context's own
// directory (statefs: ~/.statefs/contexts/<name>; parley: the profile's
// directory); the tokens live in stateDir/tokens.
func New(cfg Config, stateDir string, opts ...Option) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	if stateDir == "" {
		return nil, errors.New("oidcauth: a state directory is required")
	}

	c := &Client{
		cfg:    cfg,
		store:  newStore(stateDir),
		app:    DefaultAppName,
		http:   &http.Client{Timeout: 30 * time.Second, Transport: pinnedTransport()},
		pinned: true,
		open:   OpenBrowser,
		prompt: os.Stderr,
		now:    time.Now,
		sleep:  sleepContext,

		loginTimeout: DefaultLoginTimeout,
	}
	for _, o := range opts {
		o(c)
	}

	if err := c.checkPinned("issuer", cfg.Issuer); err != nil {
		return nil, err
	}

	// A POST carrying a code, a refresh token or a device code must reach
	// the endpoint discovery named, not wherever a 3xx points: the
	// redirect's answer is returned as is and fails as a non-200.
	post := *c.http
	post.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.post = &post

	return c, nil
}

// ErrUnpinnedLocalhost is a plain-http URL on a .localhost name with a
// client that might resolve that name through DNS.
var ErrUnpinnedLocalhost = errors.New("oidcauth: a plain-http .localhost URL needs a client that dials it at loopback (WithLoopbackPinned)")

// checkPinned refuses a plain-http URL on a .localhost name unless c.http
// dials those names at loopback. A literal loopback address needs no pin.
func (c *Client) checkPinned(what, raw string) error {
	if c.pinned {
		return nil
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || !pinnableName(u.Hostname()) {
		return nil
	}

	return fmt.Errorf("%w: %s %s", ErrUnpinnedLocalhost, what, raw)
}

// discover is Discover with the pin rule on every endpoint it names.
func (c *Client) discover(ctx context.Context) (*Provider, error) {
	p, err := Discover(ctx, c.http, c.cfg.Issuer)
	if err != nil {
		return nil, err
	}

	for name, u := range p.endpoints() {
		if err := c.checkPinned("discovery "+name, u); err != nil {
			return nil, err
		}
	}

	return p, nil
}

// pinnableName is a name that is loopback by definition but that a
// resolver may still send to DNS: a subdomain of .localhost, or
// "localhost." (the trailing dot skips the hosts file).
func pinnableName(host string) bool {
	h := strings.ToLower(host)
	return h == "localhost." || strings.HasSuffix(strings.TrimSuffix(h, "."), ".localhost")
}

// pinnedTransport is the default client's transport: names under
// .localhost are dialled at 127.0.0.1 and never sent through a proxy.
func pinnedTransport() *http.Transport {
	t := &http.Transport{
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        10,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err == nil && pinnableName(host) {
			addr = net.JoinHostPort("127.0.0.1", port)
		}

		return dialer.DialContext(ctx, network, addr)
	}
	t.Proxy = func(req *http.Request) (*url.URL, error) {
		if pinnableName(req.URL.Hostname()) {
			return nil, nil
		}

		return http.ProxyFromEnvironment(req)
	}

	return t
}

// Status is what `auth status` may show: never a token.
type Status struct {
	SignedIn   bool
	Issuer     string
	Subject    string
	Expiry     time.Time // the cached id_token's exp
	CanRefresh bool      // a refresh token is stored
}

// Status reads the store without touching the network.
func (c *Client) Status() (Status, error) {
	t, err := c.loadMine()
	if errors.Is(err, ErrSignInRequired) {
		return Status{}, nil
	}

	if err != nil {
		return Status{}, err
	}

	return Status{SignedIn: true, Issuer: t.Issuer, Subject: t.Subject, Expiry: time.Unix(t.Expiry, 0), CanRefresh: t.RefreshToken != ""}, nil
}

// loadMine reads the store and refuses a sign-in made for another issuer
// or client (the context's config changed since).
func (c *Client) loadMine() (tokens, error) {
	t, err := c.store.load()
	if errors.Is(err, errNoTokens) {
		return tokens{}, fmt.Errorf("%w: not signed in to %s", ErrSignInRequired, c.cfg.Issuer)
	}

	if err != nil {
		return tokens{}, err
	}

	if !sameIssuer(t.Issuer, c.cfg.Issuer) || t.ClientID != c.cfg.ClientID {
		return tokens{}, fmt.Errorf("%w: the stored sign-in is for another issuer or client than this context's", ErrSignInRequired)
	}

	return t, nil
}

// sameIssuer compares issuers the way discovery does: ignoring trailing
// slashes.
func sameIssuer(a, b string) bool { return strings.TrimRight(a, "/") == strings.TrimRight(b, "/") }

// sleepContext waits d or until ctx ends.
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// CacheKey names this sign-in for a cache that outlives the process (the
// statefs client's ticket cache, client.IDTokenSource): the issuer, the
// client id and the token store's path. It holds no token.
func (c *Client) CacheKey() string {
	return "oidc\x00" + strings.TrimRight(c.cfg.Issuer, "/") + "\x00" + c.cfg.ClientID + "\x00" + c.store.path()
}

// Config answers the client's configuration (public values only).
func (c *Client) Config() Config { return c.cfg }
