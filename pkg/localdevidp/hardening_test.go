package localdevidp

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// deviceFrom posts /device straight to the handler as if from addr, with
// an optional X-Forwarded-For.
func (r *flowRig) deviceFrom(addr, xff, userCode, username, password string) int {
	r.t.Helper()
	form := url.Values{"user_code": {userCode}, "username": {username}, "password": {password}, "action": {"approve"}}
	req := httptest.NewRequest(http.MethodPost, "/device", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = addr
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}

	rec := httptest.NewRecorder()
	r.idp.Handler().ServeHTTP(rec, req)
	return rec.Code
}

// One source's wrong entries lock out only that source: a blind
// cross-site form post from someone else's browser cannot deny everyone.
func TestDeviceLockoutIsPerSource(t *testing.T) {
	r := newFlowRig(t).withNative()
	right := r.startDevice("openid")["user_code"].(string)
	for i := 0; i < UserCodeMaxFailures; i++ {
		if code := r.deviceFrom("203.0.113.7:4000", "", "BCDF-GHJK", "alice", testPassword); code != http.StatusBadRequest {
			t.Fatalf("wrong code %d: %d", i, code)
		}
	}

	if code := r.deviceFrom("203.0.113.7:4001", "", right, "alice", testPassword); code != http.StatusTooManyRequests {
		t.Fatalf("the noisy source was not locked out: %d", code)
	}

	if code := r.deviceFrom("198.51.100.9:5000", "", right, "alice", testPassword); code != http.StatusOK {
		t.Fatalf("another source was locked out too: %d", code)
	}
}

// X-Forwarded-For is believed only when the provider is told to; then the
// LAST entry (the one the trusted proxy wrote) is the source.
func TestDeviceSourceForwardedFor(t *testing.T) {
	r := newFlowRig(t).withNative()
	right := r.startDevice("openid")["user_code"].(string)

	// Untrusted: rotating the header does not escape the connection's window.
	for i := 0; i < UserCodeMaxFailures; i++ {
		r.deviceFrom("10.0.0.5:1", "192.0.2."+string(rune('1'+i)), "BCDF-GHJK", "alice", testPassword)
	}

	if code := r.deviceFrom("10.0.0.5:1", "192.0.2.99", right, "alice", testPassword); code != http.StatusTooManyRequests {
		t.Fatalf("a client-set X-Forwarded-For escaped the limit: %d", code)
	}

	// Trusted: two browsers behind one proxy are two sources.
	r.idp.TrustForwardedFor = true
	for i := 0; i < UserCodeMaxFailures; i++ {
		r.deviceFrom("10.0.0.6:1", "spoofed, 192.0.2.10", "BCDF-GHJK", "alice", testPassword)
	}

	if code := r.deviceFrom("10.0.0.6:1", "192.0.2.10", right, "alice", testPassword); code != http.StatusTooManyRequests {
		t.Fatalf("the forwarded source was not locked out: %d", code)
	}

	if code := r.deviceFrom("10.0.0.6:1", "192.0.2.11", right, "alice", testPassword); code != http.StatusOK {
		t.Fatalf("another browser behind the proxy was locked out: %d", code)
	}
}

// Wrong passwords against one code deny that authorization, from
// however many sources they come.
func TestDevicePasswordLimitPerCode(t *testing.T) {
	r := newFlowRig(t).withNative()
	addUser(t, r.idp.Users, User{Username: "carol"}, "s3cret-carol")
	start := r.startDevice("openid")
	uc := start["user_code"].(string)
	for i := 0; i < UserCodeMaxPasswordFailures-1; i++ {
		if code := r.deviceFrom("192.0.2."+string(rune('1'+i))+":1", "", uc, "carol", "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("wrong password %d: %d", i, code)
		}
	}

	if code := r.deviceFrom("198.51.100.1:1", "", uc, "carol", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("last wrong password: %d", code)
	}

	if code := r.deviceFrom("198.51.100.2:1", "", uc, "carol", "s3cret-carol"); code != http.StatusBadRequest {
		t.Fatalf("the right password after the limit: %d", code)
	}

	if status, out := r.poll(start["device_code"].(string)); status != http.StatusBadRequest || out["error"] != "access_denied" {
		t.Fatalf("the tool was not told: %d %v", status, out)
	}
}

// Concurrent wrong entries from one source cannot slip past the limit:
// the check and the count are one step.
func TestDeviceConcurrentEntriesCountedOnce(t *testing.T) {
	r := newFlowRig(t).withNative()
	const n = 40
	codes := make(chan int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- r.deviceFrom("203.0.113.50:1", "", "BCDF-GHJK", "alice", testPassword)
		}()
	}

	wg.Wait()
	close(codes)
	counted := 0
	for c := range codes {
		if c == http.StatusBadRequest {
			counted++
		}
	}

	if counted != UserCodeMaxFailures {
		t.Fatalf("%d wrong entries were looked up, want exactly %d", counted, UserCodeMaxFailures)
	}
}

// Many pollers of one approved device code: exactly one gets the tokens.
func TestDeviceConcurrentPolls(t *testing.T) {
	r := newFlowRig(t).withNative()
	start := r.startDevice("openid offline_access")
	if status, body := r.devicePage(start["user_code"].(string), "alice", testPassword, "approve"); status != http.StatusOK {
		t.Fatalf("approve: %d %s", status, body)
	}

	const n = 20
	ok := make(chan bool, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, _ := r.poll(start["device_code"].(string))
			ok <- status == http.StatusOK
		}()
	}

	wg.Wait()
	close(ok)
	won := 0
	for v := range ok {
		if v {
			won++
		}
	}

	if won != 1 {
		t.Fatalf("%d pollers got tokens, want 1", won)
	}
}

// Many presenters of one refresh token: exactly one rotation wins, the
// rest are reuse, and the reuse revokes the family — the winner's new
// token included.
func TestRefreshConcurrentRotation(t *testing.T) {
	r := newFlowRig(t).withNative()
	rt := r.deviceSignIn("alice", "openid offline_access")["refresh_token"].(string)
	const n = 20
	type result struct {
		status int
		next   string
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, out := r.refresh(rt, nil)
			next, _ := out["refresh_token"].(string)
			results <- result{status, next}
		}()
	}

	wg.Wait()
	close(results)
	var winners []string
	for res := range results {
		if res.status == http.StatusOK {
			winners = append(winners, res.next)
		}
	}

	if len(winners) != 1 {
		t.Fatalf("%d rotations won, want 1", len(winners))
	}

	if status, out := r.refresh(winners[0], nil); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("the family survived a concurrent reuse: %d %v", status, out)
	}
}

// Each store refuses past MaxOutstanding, and frees room as entries
// expire; rotations do not grow the refresh store.
func TestStoresAreCapped(t *testing.T) {
	r := newFlowRig(t).withNative()
	for i := 0; i < MaxOutstanding; i++ {
		if _, _, err := r.idp.startDevice(nativeClient, "openid"); err != nil {
			t.Fatalf("device %d: %v", i, err)
		}
	}

	if status, out := r.post("/device_authorization", url.Values{"client_id": {nativeClient}, "scope": {"openid"}}); status != http.StatusServiceUnavailable || out["error"] != "temporarily_unavailable" {
		t.Fatalf("past the device cap: %d %v", status, out)
	}

	r.now = r.now.Add(DeviceCodeTTL + time.Second)
	if _, _, err := r.idp.startDevice(nativeClient, "openid"); err != nil {
		t.Fatalf("expired authorizations were not swept: %v", err)
	}

	rt := r.deviceSignIn("alice", "openid offline_access")["refresh_token"].(string)
	for i := 0; i < 50; i++ {
		_, out := r.refresh(rt, nil)
		rt = out["refresh_token"].(string)
	}

	if n := len(r.idp.flow.refresh); n != 1 {
		t.Fatalf("50 rotations left %d records, want 1", n)
	}

	for i := 1; i < MaxOutstanding; i++ {
		if _, err := r.idp.newRefreshFamily(login{clientID: nativeClient, scope: "openid offline_access"}); err != nil {
			t.Fatalf("family %d: %v", i, err)
		}
	}

	start := r.startDevice("openid offline_access")
	r.devicePage(start["user_code"].(string), "bob", testPassword, "approve")
	if status, out := r.poll(start["device_code"].(string)); status != http.StatusServiceUnavailable || out["error"] != "temporarily_unavailable" {
		t.Fatalf("past the refresh cap: %d %v", status, out)
	}

	// The live family still rotates at the cap.
	if status, _ := r.refresh(rt, nil); status != http.StatusOK {
		t.Fatalf("rotation at the cap: %d", status)
	}
}

// Retiring an expired authorization never removes a user code that has
// since been drawn again for another one.
func TestDeviceDropKeepsAReissuedUserCode(t *testing.T) {
	d := &deviceStore{}
	d.init()
	d.byDevice["old"] = &deviceAuth{userCode: "BCDFGHJK", state: deviceApproved}
	d.byDevice["new"] = &deviceAuth{userCode: "BCDFGHJK"}
	d.byUser["BCDFGHJK"] = "new"
	d.drop("old")
	if d.byUser["BCDFGHJK"] != "new" {
		t.Fatal("dropping the old authorization removed the new one's user code")
	}

	d.drop("new")
	if _, ok := d.byUser["BCDFGHJK"]; ok {
		t.Fatal("dropping an authorization kept its own user code")
	}
}
