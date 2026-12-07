package localdevidp

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// deviceSignIn runs the device grant to its token response.
func (r *flowRig) deviceSignIn(username, scope string) map[string]any {
	r.t.Helper()
	start := r.startDevice(scope)
	if status, body := r.devicePage(start["user_code"].(string), username, testPassword, "approve"); status != http.StatusOK {
		r.t.Fatalf("approve: %d %s", status, body)
	}

	status, out := r.poll(start["device_code"].(string))
	if status != http.StatusOK {
		r.t.Fatalf("token: %d %v", status, out)
	}

	return out
}

func (r *flowRig) refresh(token string, over map[string]string) (int, map[string]any) {
	r.t.Helper()
	f := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}, "client_id": {nativeClient}}
	for k, v := range over {
		f.Set(k, v)
	}

	return r.post("/token", f)
}

// A refresh answers a fresh id_token for the same person (new iat/exp,
// the original auth_time, no nonce) and a new refresh token.
func TestRefreshHappyPath(t *testing.T) {
	r := newFlowRig(t).withNative()
	first := r.deviceSignIn("alice", "openid offline_access")
	rt, _ := first["refresh_token"].(string)
	if rt == "" {
		t.Fatalf("no refresh token: %v", first)
	}

	before := payloadOf(t, first["id_token"].(string))
	r.now = r.now.Add(30 * time.Minute)
	status, out := r.refresh(rt, nil)
	if status != http.StatusOK || out["refresh_token"] == nil || out["refresh_token"] == rt {
		t.Fatalf("refresh: %d %v", status, out)
	}

	after := payloadOf(t, out["id_token"].(string))
	for _, k := range []string{"sub", "scope", "azp", "auth_time", "iss", "preferred_username", LocalDevelopmentClaim} {
		if after[k] != before[k] {
			t.Fatalf("%s changed: %v -> %v", k, before[k], after[k])
		}
	}

	if after["iat"] != float64(r.now.Unix()) || after["exp"] != float64(r.now.Add(DefaultTTL).Unix()) || after["nonce"] != nil {
		t.Fatalf("times or nonce: %v", after)
	}

	// The code grant earns one too, and its refreshed id_token drops the nonce.
	redirect := "http://127.0.0.1:5000/callback"
	resp := r.login(nativeParams(redirect, map[string]string{"scope": "openid offline_access"}), "bob", testPassword)
	u, _ := url.Parse(resp.Header.Get("Location"))
	_, code, _ := r.redeem(grantForm(u.Query().Get("code"), map[string]string{"client_id": nativeClient, "redirect_uri": redirect}), "")
	if payloadOf(t, code["id_token"].(string))["nonce"] != "n-456" || code["refresh_token"] == nil {
		t.Fatalf("code grant: %v", code)
	}

	if _, again := r.refresh(code["refresh_token"].(string), nil); payloadOf(t, again["id_token"].(string))["nonce"] != nil {
		t.Fatalf("a refreshed id_token kept the nonce: %v", again)
	}

	// -login-ttl shortens every sign-in's id_token, the refreshed ones too.
	r.idp.LoginTTL = 2 * time.Minute
	_, short := r.refresh(out["refresh_token"].(string), nil)
	if short["expires_in"] != float64(120) || payloadOf(t, short["id_token"].(string))["exp"] != float64(r.now.Add(2*time.Minute).Unix()) {
		t.Fatalf("login ttl: %v", short)
	}
}

// Every refresh token is single-use: the successor works, the spent one
// does not.
func TestRefreshRotation(t *testing.T) {
	r := newFlowRig(t).withNative()
	rt1 := r.deviceSignIn("alice", "openid offline_access")["refresh_token"].(string)
	_, out := r.refresh(rt1, nil)
	rt2 := out["refresh_token"].(string)
	_, out = r.refresh(rt2, nil)
	rt3, _ := out["refresh_token"].(string)
	if rt3 == "" || rt3 == rt2 || rt3 == rt1 {
		t.Fatalf("rotation: %v", out)
	}

	// Another client cannot use it, and a wider scope is refused — neither spends it.
	if status, out := r.refresh(rt3, map[string]string{"client_id": testClient}); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("another client: %d %v", status, out)
	}

	if status, out := r.refresh(rt3, map[string]string{"scope": "openid statefs:demo:cap:manage"}); status != http.StatusBadRequest || out["error"] != "invalid_scope" {
		t.Fatalf("wider scope: %d %v", status, out)
	}

	if status, _ := r.refresh(rt3, map[string]string{"scope": "openid"}); status != http.StatusOK {
		t.Fatalf("a narrower scope was refused: %d", status)
	}

	// Expiry.
	rt := r.deviceSignIn("bob", "openid offline_access")["refresh_token"].(string)
	r.now = r.now.Add(RefreshTTL + time.Second)
	if status, out := r.refresh(rt, nil); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("expired: %d %v", status, out)
	}
}

// Presenting a rotated refresh token revokes the whole family: the
// legitimate client's newest token dies with it. Another family (another
// sign-in) is untouched.
func TestRefreshReuseRevokesTheFamily(t *testing.T) {
	r := newFlowRig(t).withNative()
	rt1 := r.deviceSignIn("alice", "openid offline_access")["refresh_token"].(string)
	other := r.deviceSignIn("alice", "openid offline_access")["refresh_token"].(string)
	_, out := r.refresh(rt1, nil)
	rt2 := out["refresh_token"].(string)
	_, out = r.refresh(rt2, nil)
	rt3 := out["refresh_token"].(string)

	if status, out := r.refresh(rt1, nil); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("reuse: %d %v", status, out)
	}

	for _, tok := range []string{rt3, rt2, rt1} {
		if status, out := r.refresh(tok, nil); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("a token of the revoked family still works: %d %v", status, out)
		}
	}

	if status, _ := r.refresh(other, nil); status != http.StatusOK {
		t.Fatalf("another sign-in's family was revoked: %d", status)
	}
}

// No offline_access, no refresh token — on either grant.
func TestRefreshNeedsOfflineAccess(t *testing.T) {
	r := newFlowRig(t).withNative()
	if out := r.deviceSignIn("alice", "openid"); out["refresh_token"] != nil {
		t.Fatalf("device grant without offline_access: %v", out)
	}

	code, _ := r.code("alice")
	if _, out, _ := r.redeem(grantForm(code, nil), ""); out["refresh_token"] != nil {
		t.Fatalf("code grant without offline_access: %v", out)
	}

	if status, out := r.refresh("", nil); status != http.StatusBadRequest || out["error"] != "invalid_request" {
		t.Fatalf("no token: %d %v", status, out)
	}

	if status, out := r.refresh("made-up", nil); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("unknown token: %d %v", status, out)
	}
}

// Discovery advertises the device endpoint and the grants.
func TestDiscoveryAdvertisesNativeGrants(t *testing.T) {
	r := newFlowRig(t)
	resp, err := r.http.Get(r.srv.URL + "/.well-known/openid-configuration")
	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()
	var doc struct {
		Device string   `json:"device_authorization_endpoint"`
		Grants []string `json:"grant_types_supported"`
		Scopes []string `json:"scopes_supported"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}

	if doc.Device != r.idp.Issuer+"/device_authorization" || len(doc.Grants) != 3 || doc.Grants[2] != DeviceGrantType || doc.Scopes[1] != OfflineAccess {
		t.Fatalf("discovery: %+v", doc)
	}
}
