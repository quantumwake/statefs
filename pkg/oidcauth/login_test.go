package oidcauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTestClient is a Client on f's issuer with a temp profile directory,
// the fake's clock, a recorded prompt, and sleeps that only record.
func newTestClient(t *testing.T, f *fakeIdP, cfg Config, opts ...Option) (*Client, *bytes.Buffer, *[]time.Duration) {
	t.Helper()
	prompt := &bytes.Buffer{}
	base := []Option{WithHTTPClient(f.srv.Client()), WithPrompt(prompt), WithClock(f.clock), WithOpener(followBrowser(t, nil))}
	c, err := New(cfg, t.TempDir(), append(base, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	slept := &[]time.Duration{}
	c.sleep = func(ctx context.Context, d time.Duration) error {
		*slept = append(*slept, d)
		f.mu.Lock()
		now := f.now().Add(d)
		f.now = func() time.Time { return now }
		f.mu.Unlock()
		return ctx.Err()
	}

	return c, prompt, slept
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestCodeFlowSignsInAndStores(t *testing.T) {
	f := newFakeIdP(t)
	var landed atomic.Int32
	c, prompt, _ := newTestClient(t, f, f.config(FlowPKCELoopback), WithOpener(followBrowser(t, &landed)))

	id, err := c.Login(testContext(t))
	if err != nil {
		t.Fatal(err)
	}

	if id.Subject != f.subject || id.Issuer != f.issuer() {
		t.Fatalf("identity = %+v", id)
	}

	for deadline := time.Now().Add(2 * time.Second); landed.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond) // the page is written after the exchange; the browser reads it a moment later
	}

	if landed.Load() != 1 {
		t.Fatalf("the browser landed on the callback %d times", landed.Load())
	}

	stored, err := c.store.load()
	if err != nil {
		t.Fatal(err)
	}

	if stored.RefreshToken == "" || stored.IDToken == "" || stored.Subject != f.subject || stored.ClientID != f.clientID || stored.Nonce == "" {
		t.Fatalf("store is missing fields: sub=%q client=%q", stored.Subject, stored.ClientID)
	}

	if !strings.Contains(prompt.String(), f.issuer()+"/authorize?") {
		t.Fatalf("the prompt does not show the sign-in link:\n%s", prompt)
	}

	assertNoTokens(t, f, "the prompt", prompt.String())

	got, err := c.IDToken(testContext(t))
	if err != nil || got != stored.IDToken {
		t.Fatalf("IDToken after login: %v", err)
	}

	if f.refreshes.Load() != 0 {
		t.Fatal("a fresh sign-in refreshed")
	}
}

func TestCodeFlowFixedRedirectPort(t *testing.T) {
	f := newFakeIdP(t)
	cfg := f.config(FlowPKCELoopback)
	cfg.RedirectPort = freePort(t)

	var authorizeURL string
	c, _, _ := newTestClient(t, f, cfg, WithOpener(func(u string) error {
		authorizeURL = u
		return followBrowser(t, nil)(u)
	}))

	if _, err := c.Login(testContext(t)); err != nil {
		t.Fatal(err)
	}

	want := "redirect_uri=http%3A%2F%2F127.0.0.1%3A" + strconv.Itoa(cfg.RedirectPort) + "%2Fcallback"
	if !strings.Contains(authorizeURL, want) {
		t.Fatalf("authorize URL lacks the fixed redirect: %s", authorizeURL)
	}
}

// browse is one browser GET that follows redirects: final status and page.
func browse(u string) (int, string) {
	resp, err := http.Get(u)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// redirectOf pulls redirect_uri out of an authorize URL.
func redirectOf(t *testing.T, authURL string) string {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("redirect_uri")
}

// A request with the wrong state (any web page can hit a fixed port) is
// answered 400 and ignored; the real redirect still signs in, and its page
// says so only after the exchange and the id_token checks.
func TestCodeFlowIgnoresForgedCallback(t *testing.T) {
	f := newFakeIdP(t)
	cfg := f.config(FlowPKCELoopback)
	cfg.RedirectPort = freePort(t)
	pages := make(chan string, 2)
	c, _, _ := newTestClient(t, f, cfg, WithOpener(func(u string) error {
		go func() {
			code, _ := browse(redirectOf(t, u) + "?state=forged&code=attacker-code")
			pages <- fmt.Sprintf("forged %d", code)
			code, body := browse(u)
			pages <- fmt.Sprintf("real %d %v", code, strings.Contains(body, "Signed in"))
		}()
		return nil
	}))

	if _, err := c.Login(testContext(t)); err != nil {
		t.Fatalf("a forged callback ended the login: %v", err)
	}

	if got := <-pages; got != "forged 400" {
		t.Fatalf("forged callback: %s", got)
	}

	if got := <-pages; got != "real 200 true" {
		t.Fatalf("real callback: %s", got)
	}
}

func TestCodeFlowNonceMismatchRefused(t *testing.T) {
	f := newFakeIdP(t)
	f.tokenNonce = "somebody-elses-nonce"
	page := make(chan string, 1)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback), WithOpener(func(u string) error {
		go func() {
			code, body := browse(u)
			page <- fmt.Sprintf("%d %v", code, strings.Contains(body, "Sign-in failed"))
		}()
		return nil
	}))

	_, err := c.Login(testContext(t))
	if !errors.Is(err, ErrNonceMismatch) {
		t.Fatalf("err = %v, want ErrNonceMismatch", err)
	}

	if got := <-page; got != "400 true" {
		t.Fatalf("the browser was not told the sign-in failed: %s", got)
	}

	if _, err := c.store.load(); !errors.Is(err, errNoTokens) {
		t.Fatalf("a nonce mismatch stored a sign-in: %v", err)
	}
}

func TestCodeFlowDenied(t *testing.T) {
	f := newFakeIdP(t)
	f.denyAuthorize = true
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))

	if _, err := c.Login(testContext(t)); !errors.Is(err, ErrDenied) {
		t.Fatalf("err = %v, want ErrDenied", err)
	}
}

// With no browser and no caller deadline, the login timeout still ends the
// login (and closes the listener).
func TestCodeFlowLoginTimeout(t *testing.T) {
	f := newFakeIdP(t)
	c, prompt, _ := newTestClient(t, f, f.config(FlowPKCELoopback),
		WithOpener(func(string) error { return errors.New("no browser") }), WithLoginTimeout(300*time.Millisecond))

	if _, err := c.Login(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the login timeout", err)
	}

	if !strings.Contains(prompt.String(), "/authorize?") || !strings.Contains(prompt.String(), "could not open a browser") {
		t.Fatalf("prompt:\n%s", prompt)
	}
}

func TestCallbackHandler(t *testing.T) {
	got := make(chan callback, 1)
	srv := httptest.NewServer(callbackHandler("s1", "statefs", got))
	defer srv.Close()

	if code, _ := browse(srv.URL + "/favicon.ico"); code != http.StatusNotFound {
		t.Fatalf("favicon: %d", code)
	}

	if code, _ := browse(srv.URL + "/callback?state=nope&code=c0"); code != http.StatusBadRequest {
		t.Fatalf("wrong state: %d", code)
	}

	select {
	case cb := <-got:
		t.Fatalf("a wrong-state request reached the login: %+v", cb)
	default:
	}

	page := make(chan string, 1)
	go func() {
		code, body := browse(srv.URL + "/callback?state=s1&code=c1")
		page <- fmt.Sprintf("%d %v", code, strings.Contains(body, "Signed in"))
	}()

	cb := <-got
	if cb.code != "c1" || cb.err != nil {
		t.Fatalf("callback = %+v", cb)
	}

	select {
	case p := <-page:
		t.Fatalf("the page was written before the login's verdict: %s", p)
	case <-time.After(100 * time.Millisecond):
	}

	cb.reply <- nil
	if p := <-page; p != "200 true" {
		t.Fatalf("page: %s", p)
	}
	<-cb.done

	if code, _ := browse(srv.URL + "/callback?state=s1&code=c2"); code != http.StatusGone {
		t.Fatalf("second callback: %d", code)
	}
}

func TestDeviceFlowPendingSlowDownSuccess(t *testing.T) {
	f := newFakeIdP(t)
	f.device = []string{"authorization_pending", "slow_down", ""}
	c, prompt, slept := newTestClient(t, f, f.config(FlowDevice))

	id, err := c.Login(testContext(t))
	if err != nil {
		t.Fatal(err)
	}

	if id.Subject != f.subject {
		t.Fatalf("identity = %+v", id)
	}

	want := []time.Duration{5 * time.Second, 5 * time.Second, 10 * time.Second}
	if len(*slept) != len(want) {
		t.Fatalf("slept %v, want %v", *slept, want)
	}
	for i := range want {
		if (*slept)[i] != want[i] {
			t.Fatalf("slept %v, want %v (slow_down adds 5 s)", *slept, want)
		}
	}

	if f.devicePolls.Load() != 3 {
		t.Fatalf("polled %d times", f.devicePolls.Load())
	}

	for _, s := range []string{"WDJB-MJHT", f.issuer() + "/device"} {
		if !strings.Contains(prompt.String(), s) {
			t.Fatalf("prompt lacks %q:\n%s", s, prompt)
		}
	}

	assertNoTokens(t, f, "the prompt", prompt.String())
	t.Logf("device sign-in transcript:\n%s", prompt)
}

func TestDeviceFlowExpiredToken(t *testing.T) {
	f := newFakeIdP(t)
	f.device = []string{"authorization_pending", "expired_token"}
	c, _, _ := newTestClient(t, f, f.config(FlowDevice))

	if _, err := c.Login(testContext(t)); !errors.Is(err, ErrExpired) {
		t.Fatalf("err = %v, want ErrExpired", err)
	}
}

// The code's own expires_in ends the polling even if the provider keeps
// saying pending.
func TestDeviceFlowLocalDeadline(t *testing.T) {
	f := newFakeIdP(t)
	f.deviceExpires = 12
	f.device = []string{"authorization_pending", "authorization_pending", "authorization_pending", "authorization_pending"}
	c, _, _ := newTestClient(t, f, f.config(FlowDevice))

	if _, err := c.Login(testContext(t)); !errors.Is(err, ErrExpired) {
		t.Fatalf("err = %v, want ErrExpired", err)
	}

	if f.devicePolls.Load() != 2 {
		t.Fatalf("polled %d times inside a 12 s code at 5 s intervals, want 2", f.devicePolls.Load())
	}
}

func TestDeviceFlowDenied(t *testing.T) {
	f := newFakeIdP(t)
	f.device = []string{"access_denied"}
	c, _, _ := newTestClient(t, f, f.config(FlowDevice))

	if _, err := c.Login(testContext(t)); !errors.Is(err, ErrDenied) {
		t.Fatalf("err = %v, want ErrDenied", err)
	}

	if _, err := c.store.load(); !errors.Is(err, errNoTokens) {
		t.Fatal("a denied sign-in stored tokens")
	}
}

// The browser page names the tool: statefs by default, the caller's name
// with WithAppName, escaped.
func TestCallbackPageNamesTheTool(t *testing.T) {
	c, err := New(Config{Issuer: "https://idp.example", ClientID: "cli"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if c.app != DefaultAppName {
		t.Fatalf("default app %q", c.app)
	}

	c, err = New(Config{Issuer: "https://idp.example", ClientID: "cli"}, t.TempDir(), WithAppName("<parley>"))
	if err != nil || c.app != "<parley>" {
		t.Fatalf("WithAppName: %q, %v", c.app, err)
	}

	got := make(chan callback, 1)
	srv := httptest.NewServer(callbackHandler("s1", c.app, got))
	defer srv.Close()

	page := make(chan string, 1)
	go func() {
		_, body := browse(srv.URL + "/callback?state=s1&code=c1")
		page <- body
	}()

	cb := <-got
	cb.reply <- nil
	if body := <-page; !strings.Contains(body, "<title>&lt;parley&gt;</title>") {
		t.Fatalf("page: %s", body)
	}
}
