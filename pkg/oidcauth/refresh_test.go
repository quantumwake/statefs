package oidcauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain doubles as the child process of the multi-process tests: the
// test binary re-executed with OIDCAUTH_TEST_CHILD set runs one IDToken
// (or one RunIDToken) against the parent's fake provider and exits.
func TestMain(m *testing.M) {
	switch os.Getenv("OIDCAUTH_TEST_CHILD") {
	case "":
		os.Exit(m.Run())
	case "idtoken":
		os.Exit(childIDToken())
	case "entry":
		os.Exit(childEntry())
	default:
		os.Exit(99)
	}
}

func childClient() (*Client, error) {
	cfg := Config{Issuer: os.Getenv("OIDCAUTH_TEST_ISSUER"), ClientID: os.Getenv("OIDCAUTH_TEST_CLIENT")}
	return New(cfg, os.Getenv("OIDCAUTH_TEST_DIR"))
}

func childIDToken() int {
	c, err := childClient()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	tok, err := c.IDToken(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	fmt.Println(tok)
	return 0
}

func childEntry() int {
	c, err := childClient()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	return RunIDToken(context.Background(), c, os.Stdout, os.Stderr, "statefs login --context test")
}

// childEnv is the environment a child needs to reach f and the profile.
func childEnv(mode string, f *fakeIdP, dir string) []string {
	return append(os.Environ(), "OIDCAUTH_TEST_CHILD="+mode, "OIDCAUTH_TEST_ISSUER="+f.issuer(),
		"OIDCAUTH_TEST_CLIENT="+f.clientID, "OIDCAUTH_TEST_DIR="+dir)
}

// signIn runs the code flow so the store holds a sign-in.
func signIn(t *testing.T, c *Client) {
	t.Helper()
	if _, err := c.Login(testContext(t)); err != nil {
		t.Fatal(err)
	}
}

// signInStale signs in with the provider's clock two hours back, so the
// stored id_token expired an hour ago in real time; then the clock is real
// again.
func signInStale(t *testing.T, f *fakeIdP, c *Client) {
	t.Helper()
	f.setNow(func() time.Time { return time.Now().Add(-2 * time.Hour) })
	signIn(t, c)
	f.setNow(time.Now)
}

func (f *fakeIdP) setNow(now func() time.Time) {
	f.mu.Lock()
	f.now = now
	f.mu.Unlock()
}

// advance moves the provider's (and so the client's) clock by d.
func (f *fakeIdP) advance(d time.Duration) {
	f.mu.Lock()
	at := f.now().Add(d)
	f.now = func() time.Time { return at }
	f.mu.Unlock()
}

func TestIDTokenCachedMakesNoRequest(t *testing.T) {
	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)

	before := f.requests.Load()
	// Outside the refresh window by 30 s. exp is whole Unix seconds (up to
	// 1 s lost) and the clock moved on since sign-in, so a 1 s margin let a
	// slow runner land inside the window and refresh (CI run 47703586091).
	f.advance(f.idTTL - RefreshSkew - 30*time.Second)
	for range 5 {
		if _, err := c.IDToken(testContext(t)); err != nil {
			t.Fatal(err)
		}
	}

	if n := f.requests.Load() - before; n != 0 {
		t.Fatalf("a cached id_token made %d requests", n)
	}
}

func TestIDTokenRefreshesInsideSkewAndRotates(t *testing.T) {
	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)
	old, _ := c.store.load()

	f.advance(f.idTTL - 30*time.Second) // 30 s left: inside the 60 s skew
	got, err := c.IDToken(testContext(t))
	if err != nil {
		t.Fatal(err)
	}

	now, _ := c.store.load()
	switch {
	case f.refreshes.Load() != 1:
		t.Fatalf("refreshes = %d", f.refreshes.Load())
	case got == old.IDToken || got != now.IDToken:
		t.Fatal("the refreshed id_token was not returned and stored")
	case now.RefreshToken == old.RefreshToken:
		t.Fatal("the rotated refresh token was not stored")
	case now.Expiry <= old.Expiry:
		t.Fatal("exp did not move forward")
	}
}

// A spent refresh token presented again (a stale copy of the store) is
// reuse: the provider revokes the family, the client clears the store and
// answers ErrSignInRequired, and makes no further request after that.
func TestIDTokenReuseIsSignInRequired(t *testing.T) {
	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)
	stale, _ := c.store.load()

	f.advance(2 * time.Hour)
	if _, err := c.IDToken(testContext(t)); err != nil {
		t.Fatal(err)
	}

	if err := c.store.save(stale); err != nil { // put the spent refresh token back
		t.Fatal(err)
	}

	f.advance(2 * time.Hour)
	_, err := c.IDToken(testContext(t))
	if !errors.Is(err, ErrSignInRequired) {
		t.Fatalf("err = %v, want ErrSignInRequired", err)
	}

	if f.reuses.Load() != 1 {
		t.Fatalf("reuses = %d", f.reuses.Load())
	}

	if _, err := c.store.load(); !errors.Is(err, errNoTokens) {
		t.Fatalf("invalid_grant left the store in place: %v", err)
	}

	assertNoTokens(t, f, "the error", err.Error())

	before := f.requests.Load()
	if _, err := c.IDToken(testContext(t)); !errors.Is(err, ErrSignInRequired) {
		t.Fatalf("after clearing: %v", err)
	}

	if f.requests.Load() != before {
		t.Fatal("a cleared store still called the provider")
	}
}

func TestIDTokenWithoutRefreshTokenNeedsSignIn(t *testing.T) {
	f := newFakeIdP(t)
	f.issueRefresh = false
	c, prompt, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)

	if !strings.Contains(prompt.String(), "no refresh token") {
		t.Fatalf("login did not warn about the missing refresh token:\n%s", prompt)
	}

	f.advance(2 * time.Hour)
	if _, err := c.IDToken(testContext(t)); !errors.Is(err, ErrSignInRequired) {
		t.Fatalf("err = %v, want ErrSignInRequired", err)
	}
}

func TestIDTokenRefusesAnotherProfilesSignIn(t *testing.T) {
	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)

	cfg := f.config(FlowPKCELoopback)
	cfg.ClientID = "another-client"
	other, err := New(cfg, filepath.Dir(c.store.dir), WithHTTPClient(f.srv.Client()))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := other.IDToken(testContext(t)); !errors.Is(err, ErrSignInRequired) {
		t.Fatalf("err = %v, want ErrSignInRequired", err)
	}
}

// N goroutines, each with its own Client on one profile, all find the
// id_token stale at once: exactly one refresh, no reuse, one answer.
func TestIDTokenConcurrentGoroutinesRefreshOnce(t *testing.T) {
	f := newFakeIdP(t)
	f.refreshDelay = 50 * time.Millisecond
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)
	dir := filepath.Dir(c.store.dir)
	f.advance(2 * time.Hour)

	const n = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	got := make([]string, n)
	errs := make([]error, n)
	ctx := testContext(t)
	for i := range n {
		peer, err := New(f.config(FlowPKCELoopback), dir, WithHTTPClient(f.srv.Client()), WithClock(f.clock))
		if err != nil {
			t.Fatal(err)
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i], errs[i] = peer.IDToken(ctx)
		}()
	}

	close(start)
	wg.Wait()

	for i := range n {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}

		if got[i] != got[0] {
			t.Fatalf("goroutine %d got a different token", i)
		}
	}

	if f.refreshes.Load() != 1 || f.reuses.Load() != 0 {
		t.Fatalf("refreshes = %d, reuses = %d; want 1, 0", f.refreshes.Load(), f.reuses.Load())
	}
}

// The same with N processes: the test binary re-executed, each a separate
// parley-like process holding its own flock attempt.
func TestIDTokenConcurrentProcessesRefreshOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes")
	}

	f := newFakeIdP(t)
	f.refreshDelay = 100 * time.Millisecond
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signInStale(t, f, c)
	dir := filepath.Dir(c.store.dir)

	const n = 8
	type result struct {
		out, errOut bytes.Buffer
		err         error
	}
	res := make([]*result, n)
	cmds := make([]*exec.Cmd, n)
	for i := range n {
		res[i] = &result{}
		cmds[i] = exec.Command(os.Args[0])
		cmds[i].Env = childEnv("idtoken", f, dir)
		cmds[i].Stdout, cmds[i].Stderr = &res[i].out, &res[i].errOut
	}

	for i := range n {
		if err := cmds[i].Start(); err != nil {
			t.Fatal(err)
		}
	}

	for i := range n {
		res[i].err = cmds[i].Wait()
	}

	first := res[0].out.String()
	for i, r := range res {
		if r.err != nil {
			t.Fatalf("process %d: %v: %s", i, r.err, r.errOut.String())
		}

		if r.out.String() != first || first == "" {
			t.Fatalf("process %d printed a different token", i)
		}
	}

	if f.refreshes.Load() != 1 || f.reuses.Load() != 0 {
		t.Fatalf("refreshes = %d, reuses = %d; want 1, 0", f.refreshes.Load(), f.reuses.Load())
	}
}

func TestLogoutRevokesAndClears(t *testing.T) {
	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)

	out := &bytes.Buffer{}
	if err := RunLogout(testContext(t), c, out); err != nil {
		t.Fatal(err)
	}

	if f.revocations.Load() != 1 || !strings.Contains(out.String(), "Signed out.") {
		t.Fatalf("revocations = %d, out = %q", f.revocations.Load(), out)
	}

	if _, err := c.IDToken(testContext(t)); !errors.Is(err, ErrSignInRequired) {
		t.Fatalf("after logout: %v", err)
	}

	st, err := c.Status()
	if err != nil || st.SignedIn {
		t.Fatalf("status after logout = %+v, %v", st, err)
	}
}
