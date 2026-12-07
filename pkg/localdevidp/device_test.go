package localdevidp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// startDevice runs POST /device_authorization for the native client.
func (r *flowRig) startDevice(scope string) map[string]any {
	r.t.Helper()
	status, out := r.post("/device_authorization", url.Values{"client_id": {nativeClient}, "scope": {scope}})
	if status != http.StatusOK {
		r.t.Fatalf("device_authorization: %d %v", status, out)
	}

	return out
}

// post posts a form and decodes the JSON answer.
func (r *flowRig) post(path string, form url.Values) (int, map[string]any) {
	r.t.Helper()
	resp, err := r.http.PostForm(r.srv.URL+path, form)
	if err != nil {
		r.t.Fatal(err)
	}

	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		r.t.Fatal(err)
	}

	return resp.StatusCode, out
}

// devicePage posts the /device page and answers the status and body.
func (r *flowRig) devicePage(userCode, username, password, action string) (int, string) {
	r.t.Helper()
	resp, err := r.http.PostForm(r.srv.URL+"/device", url.Values{"user_code": {userCode}, "username": {username},
		"password": {password}, "action": {action}})
	if err != nil {
		r.t.Fatal(err)
	}

	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// poll is the device grant's token request.
func (r *flowRig) poll(deviceCode string) (int, map[string]any) {
	r.t.Helper()
	return r.post("/token", url.Values{"grant_type": {DeviceGrantType}, "device_code": {deviceCode}, "client_id": {nativeClient}})
}

// The whole device grant: codes, pending, the page approving, the token
// response (once), and the same username as the same subject.
func TestDeviceFlowHappyPath(t *testing.T) {
	r := newFlowRig(t).withNative()
	start := r.startDevice("openid")
	userCode, _ := start["user_code"].(string)
	deviceCode, _ := start["device_code"].(string)
	if len(userCode) != 9 || userCode[4] != '-' || normalizeUserCode(userCode) == "" || deviceCode == "" {
		t.Fatalf("codes: %v", start)
	}

	if start["verification_uri"] != r.idp.Issuer+"/device" ||
		start["verification_uri_complete"] != r.idp.Issuer+"/device?user_code="+userCode ||
		start["expires_in"] != float64(600) || start["interval"] != float64(5) {
		t.Fatalf("start: %v", start)
	}

	if status, out := r.poll(deviceCode); status != http.StatusBadRequest || out["error"] != "authorization_pending" {
		t.Fatalf("pending: %d %v", status, out)
	}

	resp, err := r.http.Get(r.srv.URL + "/device?user_code=" + userCode)
	if err != nil {
		t.Fatal(err)
	}

	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), "MOCK sign-in") || !strings.Contains(string(page), userCode) {
		t.Fatalf("page: %d %s", resp.StatusCode, page)
	}

	// Typed loosely: lower case, no dash.
	status, body := r.devicePage(strings.ToLower(strings.ReplaceAll(userCode, "-", "")), "Alice", testPassword, "approve")
	if status != http.StatusOK || !strings.Contains(body, "Approved") {
		t.Fatalf("approve: %d %s", status, body)
	}

	r.now = r.now.Add(DeviceInterval)
	status, out := r.poll(deviceCode)
	if status != http.StatusOK || out["refresh_token"] != nil || out["access_token"] == nil {
		t.Fatalf("token: %d %v", status, out)
	}

	claims := payloadOf(t, out["id_token"].(string))
	if claims["sub"] != StableSubject("alice") || claims["scope"] != "openid" || claims["email"] != "alice@example.test" ||
		claims[LocalDevelopmentClaim] != true || claims["nonce"] != nil || claims["azp"] != nativeClient {
		t.Fatalf("claims: %v", claims)
	}

	// Once: the device_code is spent, and the user code with it.
	if status, out := r.poll(deviceCode); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("redeemed twice: %d %v", status, out)
	}

	if status, _ := r.devicePage(userCode, "alice", testPassword, "approve"); status != http.StatusBadRequest {
		t.Fatalf("a user code approved twice: %d", status)
	}

	// Another client cannot redeem it, and a browser client cannot start one.
	second := r.startDevice("openid")
	if status, out := r.post("/token", url.Values{"grant_type": {DeviceGrantType}, "device_code": {second["device_code"].(string)}, "client_id": {testClient}}); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("another client polled: %d %v", status, out)
	}

	if status, out := r.post("/device_authorization", url.Values{"client_id": {testClient}, "scope": {"openid"}}); status != http.StatusBadRequest || out["error"] != "unauthorized_client" {
		t.Fatalf("a browser client started a device grant: %d %v", status, out)
	}

	if status, out := r.post("/device_authorization", url.Values{"client_id": {nativeClient}, "scope": {"profile"}}); status != http.StatusBadRequest || out["error"] != "invalid_scope" {
		t.Fatalf("no openid: %d %v", status, out)
	}
}

// Polling faster than the interval is slow_down, and the interval grows
// by DeviceSlowDown each time; polling at the grown interval is pending.
func TestDeviceFlowSlowDown(t *testing.T) {
	r := newFlowRig(t).withNative()
	dc := r.startDevice("openid")["device_code"].(string)
	if _, out := r.poll(dc); out["error"] != "authorization_pending" {
		t.Fatalf("first poll: %v", out)
	}

	r.now = r.now.Add(time.Second)
	if _, out := r.poll(dc); out["error"] != "slow_down" {
		t.Fatalf("too soon: %v", out)
	}

	// The interval is now 10 s: 6 s later is still too soon.
	r.now = r.now.Add(6 * time.Second)
	if _, out := r.poll(dc); out["error"] != "slow_down" {
		t.Fatalf("too soon for the grown interval: %v", out)
	}

	r.now = r.now.Add(DeviceInterval + 2*DeviceSlowDown)
	if _, out := r.poll(dc); out["error"] != "authorization_pending" {
		t.Fatalf("at the grown interval: %v", out)
	}
}

// Past expires_in the poll is expired_token, and the page refuses the code.
func TestDeviceFlowExpiry(t *testing.T) {
	r := newFlowRig(t).withNative()
	start := r.startDevice("openid")
	r.now = r.now.Add(DeviceCodeTTL + time.Second)
	if status, _ := r.devicePage(start["user_code"].(string), "alice", testPassword, "approve"); status != http.StatusBadRequest {
		t.Fatalf("an expired code approved: %d", status)
	}

	if status, out := r.poll(start["device_code"].(string)); status != http.StatusBadRequest || out["error"] != "expired_token" {
		t.Fatalf("expired: %d %v", status, out)
	}
}

// Deny answers access_denied, once.
func TestDeviceFlowDenied(t *testing.T) {
	r := newFlowRig(t).withNative()
	start := r.startDevice("openid")
	if status, body := r.devicePage(start["user_code"].(string), "", "", "deny"); status != http.StatusOK || !strings.Contains(body, "Denied") {
		t.Fatalf("deny: %d %s", status, body)
	}

	if status, out := r.poll(start["device_code"].(string)); status != http.StatusBadRequest || out["error"] != "access_denied" {
		t.Fatalf("denied: %d %v", status, out)
	}

	if _, out := r.poll(start["device_code"].(string)); out["error"] != "invalid_grant" {
		t.Fatalf("after denial: %v", out)
	}
}

// Wrong codes (and wrong passwords) count against the source's
// window: past UserCodeMaxFailures even the right code is refused from
// that source, until the window passes.
func TestDeviceFlowUserCodeBruteForce(t *testing.T) {
	r := newFlowRig(t).withNative()
	addUser(t, r.idp.Users, User{Username: "carol", Subject: "carol"}, "s3cret-carol")
	start := r.startDevice("openid")
	right := start["user_code"].(string)
	if status, _ := r.devicePage(right, "carol", "wrong", "approve"); status != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", status)
	}

	for i := 1; i < UserCodeMaxFailures; i++ {
		if status, _ := r.devicePage("BCDF-GHJK", "alice", testPassword, "approve"); status != http.StatusBadRequest {
			t.Fatalf("wrong code %d: %d", i, status)
		}
	}

	if status, body := r.devicePage(right, "carol", "s3cret-carol", "approve"); status != http.StatusTooManyRequests {
		t.Fatalf("past the limit: %d %s", status, body)
	}

	r.now = r.now.Add(UserCodeFailureWindow)
	if status, body := r.devicePage(right, "carol", "s3cret-carol", "approve"); status != http.StatusOK {
		t.Fatalf("after the window: %d %s", status, body)
	}

	r.now = r.now.Add(DeviceInterval)
	if status, out := r.poll(start["device_code"].(string)); status != http.StatusOK || payloadOf(t, out["id_token"].(string))["sub"] != "carol" {
		t.Fatalf("seeded user's token: %d %v", status, out)
	}
}

func TestUserCodeShape(t *testing.T) {
	taken := map[string]string{}
	for i := 0; i < 200; i++ {
		c, err := newUserCode(taken)
		if err != nil || len(c) != userCodeLen || normalizeUserCode(displayUserCode(c)) != c {
			t.Fatalf("%q %v", c, err)
		}

		taken[c] = "x"
	}

	for _, bad := range []string{"", "BCDF-GHJ", "BCDF-GHJKL", "ABCD-EFGH", "BCDF-GHJ1"} {
		if normalizeUserCode(bad) != "" {
			t.Fatalf("%q normalized", bad)
		}
	}
}
