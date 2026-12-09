package oidcauth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Tests for the fixes from a review.

// A login finishing while a refresh is in flight waits for the lock, so
// the refresh's invalid_grant cannot clear the new sign-in.
func TestLoginSaveWaitsForARefreshInFlight(t *testing.T) {
	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)
	old, _ := c.store.load()

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.onRefresh = func() {
		once.Do(func() {
			f.mu.Lock()
			for rt, fam := range f.live { // the provider will refuse this refresh
				if rt == old.RefreshToken {
					f.revoked[fam] = true
				}
			}
			f.mu.Unlock()
			close(entered)
			<-release
		})
	}

	f.advance(2 * time.Hour)
	refreshErr := make(chan error, 1)
	go func() {
		_, err := c.IDToken(context.Background())
		refreshErr <- err
	}()
	<-entered

	login := make(chan error, 1)
	go func() {
		_, err := c.Login(context.Background())
		login <- err
	}()

	time.Sleep(300 * time.Millisecond) // without the lock, the login would have saved by now
	close(release)

	if err := <-refreshErr; !errors.Is(err, ErrSignInRequired) {
		t.Fatalf("refresh: %v", err)
	}

	if err := <-login; err != nil {
		t.Fatal(err)
	}

	now, err := c.store.load()
	if err != nil || now.RefreshToken == old.RefreshToken {
		t.Fatalf("the new sign-in was lost: %v", err)
	}
}

// invalid_grant clears the store only if it still holds the presented
// refresh token; a newer sign-in written meanwhile survives and answers.
func TestInvalidGrantKeepsANewerSignIn(t *testing.T) {
	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)
	old, _ := c.store.load()
	f.advance(2 * time.Hour)

	newer := old
	newer.RefreshToken = "rt-written-meanwhile"
	newer.IDToken = f.idToken(map[string]any{"nonce": old.Nonce})
	newer.Expiry = f.clock().Add(time.Hour).Unix()
	f.onRefresh = func() {
		f.mu.Lock()
		f.revoked[f.live[old.RefreshToken]] = true
		f.mu.Unlock()
		if err := c.store.save(newer); err != nil { // a writer that skipped the lock
			t.Error(err)
		}
	}

	got, err := c.IDToken(testContext(t))
	if err != nil || got != newer.IDToken {
		t.Fatalf("got the newer sign-in: %v, err %v", got == newer.IDToken, err)
	}

	if now, err := c.store.load(); err != nil || now.RefreshToken != newer.RefreshToken {
		t.Fatalf("the newer sign-in was cleared: %v", err)
	}
}

// The refresh POST is not started when the caller's deadline is too close.
func TestRefreshNotStartedWithoutBudget(t *testing.T) {
	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)
	f.advance(2 * time.Hour)

	ctx, cancel := context.WithTimeout(context.Background(), minRefreshBudget/2)
	defer cancel()
	if _, err := c.IDToken(ctx); !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}

	if f.refreshes.Load() != 0 {
		t.Fatal("a refresh was sent without the budget to finish it")
	}

	if _, err := c.IDToken(testContext(t)); err != nil {
		t.Fatalf("the retry: %v", err)
	}
}

// Once sent, the refresh finishes and is saved even if the caller cancels:
// the rotated refresh token is kept, and nothing is reused later.
func TestRefreshOutlivesACancelledCaller(t *testing.T) {
	f := newFakeIdP(t)
	f.refreshDelay = 200 * time.Millisecond
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)
	old, _ := c.store.load()
	f.advance(2 * time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	f.onRefresh = cancel
	if _, err := c.IDToken(ctx); err != nil {
		t.Fatalf("a cancel after the POST was sent lost the refresh: %v", err)
	}

	now, _ := c.store.load()
	if now.RefreshToken == old.RefreshToken {
		t.Fatal("the rotated refresh token was not saved")
	}

	f.onRefresh = nil
	f.advance(2 * time.Hour)
	if _, err := c.IDToken(testContext(t)); err != nil || f.reuses.Load() != 0 {
		t.Fatalf("next refresh: %v, reuses %d", err, f.reuses.Load())
	}
}

// A refresh uses the token endpoint cached at sign-in: no discovery.
func TestRefreshUsesTheCachedTokenEndpoint(t *testing.T) {
	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)
	before := f.discoveries.Load()
	f.advance(2 * time.Hour)

	if _, err := c.IDToken(testContext(t)); err != nil {
		t.Fatal(err)
	}

	if f.refreshes.Load() != 1 || f.discoveries.Load() != before {
		t.Fatalf("refreshes %d, discoveries during refresh %d", f.refreshes.Load(), f.discoveries.Load()-before)
	}
}

// Logout never sends one issuer's refresh token to another issuer.
func TestLogoutRevokesOnlyAtTheSignInsIssuer(t *testing.T) {
	a, b := newFakeIdP(t), newFakeIdP(t)
	ca, _, _ := newTestClient(t, a, a.config(FlowPKCELoopback))
	signIn(t, ca)

	cb, err := New(b.config(FlowPKCELoopback), filepath.Dir(ca.store.dir), WithHTTPClient(b.srv.Client()))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := cb.Logout(testContext(t)); err != nil {
		t.Fatal(err)
	}

	if a.revocations.Load() != 0 || b.revocations.Load() != 0 || b.requests.Load() != 0 {
		t.Fatalf("revocations a=%d b=%d, requests to b=%d", a.revocations.Load(), b.revocations.Load(), b.requests.Load())
	}

	if _, err := ca.store.load(); !errors.Is(err, errNoTokens) {
		t.Fatal("logout left the store in place")
	}
}

// RFC 8628 §3.5: a 503 and a dropped connection slow the polling down
// (doubling) instead of ending the sign-in.
func TestDeviceFlowBacksOffOnServerTrouble(t *testing.T) {
	f := newFakeIdP(t)
	f.device = []string{"http_503", "drop", ""}
	c, _, slept := newTestClient(t, f, f.config(FlowDevice))

	if _, err := c.Login(testContext(t)); err != nil {
		t.Fatal(err)
	}

	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second}
	if len(*slept) != 3 || (*slept)[0] != want[0] || (*slept)[1] != want[1] || (*slept)[2] != want[2] {
		t.Fatalf("slept %v, want %v", *slept, want)
	}
}

// A token POST is never redirected: the code or refresh token goes only
// to the endpoint discovery named.
func TestTokenPOSTRefusesRedirects(t *testing.T) {
	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)
	f.advance(2 * time.Hour)
	f.tokenRedirect = true

	_, err := c.IDToken(testContext(t))
	var te *TokenError
	if !errors.As(err, &te) || te.Status != 307 {
		t.Fatalf("err = %v, want the 307 itself", err)
	}

	if f.elsewhere.Load() != 0 {
		t.Fatal("the refresh token followed the redirect")
	}

	if _, err := c.store.load(); err != nil {
		t.Fatalf("a redirect cost the sign-in: %v", err)
	}
}

func TestProviderErrorTextIsCleaned(t *testing.T) {
	desc := "bad\n\x1b[31mred\x1b[0m\r" + strings.Repeat("x", 1000)
	err := decodeTokenError(400, []byte(`{"error":"invalid_grant\u0007","error_description":`+quote(desc)+`}`))
	var te *TokenError
	if !errors.As(err, &te) || te.Code != "invalid_grant" {
		t.Fatalf("code = %q", te.Code)
	}

	if strings.ContainsAny(te.Description, "\n\r\x1b") || len([]rune(te.Description)) > maxErrorDescription+3 {
		t.Fatalf("description not cleaned: %q", te.Description)
	}
}

// If the refreshed sign-in cannot be saved, this call still gets the
// fresh id_token (and a warning), rather than nothing.
func TestSaveFailureStillReturnsTheFreshToken(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs unix permissions that bind")
	}

	f := newFakeIdP(t)
	c, prompt, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)
	old, _ := c.store.load()
	f.advance(2 * time.Hour)

	if err := os.Chmod(c.store.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(c.store.dir, 0o700)

	got, err := c.IDToken(testContext(t))
	if err != nil || got == "" || got == old.IDToken {
		t.Fatalf("err %v, fresh token returned: %v", err, got != "" && got != old.IDToken)
	}

	if !strings.Contains(prompt.String(), "could not be saved") {
		t.Fatalf("no warning: %q", prompt)
	}

	assertNoTokens(t, f, "the warning", prompt.String())
}

func TestSaveSweepsStaleTempFiles(t *testing.T) {
	s := newStore(t.TempDir())
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	stale, fresh := filepath.Join(s.dir, ".oidc-111.json"), filepath.Join(s.dir, ".oidc-222.json")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * staleTempAge)
	os.Chtimes(stale, old, old)

	if err := s.save(tokens{Issuer: "https://idp.example", ClientID: "c", IDToken: "x.y.z"}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a stale temp file survived the save")
	}

	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("a recent temp file (maybe a peer's in-flight save) was removed")
	}
}

func quote(s string) string {
	b, _ := jsonMarshal(s)
	return string(b)
}
