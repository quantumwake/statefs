package localdevidp

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const nativeClient = "parley"

// withNative registers the parley native client on the rig.
func (r *flowRig) withNative() *flowRig {
	r.t.Helper()
	c, err := ParseClient(nativeClient + "=native")
	if err != nil {
		r.t.Fatal(err)
	}

	if err := r.idp.RegisterClient(c); err != nil {
		r.t.Fatal(err)
	}

	return r
}

func nativeParams(redirect string, over map[string]string) url.Values {
	v := authParams(over)
	v.Set("client_id", nativeClient)
	v.Set("redirect_uri", redirect)
	return v
}

// A loopback redirect matches the registration on ANY port, on either IP
// literal, and the whole code flow runs through it; the token endpoint
// answers no CORS for a native client.
func TestNativeLoopbackAnyPort(t *testing.T) {
	r := newFlowRig(t).withNative()
	for _, redirect := range []string{
		"http://127.0.0.1:53682/callback", "http://127.0.0.1:1/callback", "http://127.0.0.1/callback",
		"http://[::1]:49152/callback",
	} {
		resp := r.login(nativeParams(redirect, nil), "alice", testPassword)
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, redirect+"?code=") {
			t.Fatalf("%s: %d %s", redirect, resp.StatusCode, loc)
		}

		u, _ := url.Parse(loc)
		form := grantForm(u.Query().Get("code"), map[string]string{"client_id": nativeClient, "redirect_uri": redirect})
		status, out, h := r.redeem(form, "http://127.0.0.1:53682")
		if status != http.StatusOK || out["id_token"] == nil {
			t.Fatalf("%s redeem: %d %v", redirect, status, out)
		}

		if h.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("CORS for a native client: %v", h)
		}

		// The redemption's redirect_uri is still exact: another port is refused.
		resp = r.login(nativeParams(redirect, nil), "alice", testPassword)
		u, _ = url.Parse(resp.Header.Get("Location"))
		other := grantForm(u.Query().Get("code"), map[string]string{"client_id": nativeClient, "redirect_uri": "http://127.0.0.1:9/callback"})
		if status, _, _ := r.redeem(other, ""); status != http.StatusBadRequest {
			t.Fatalf("%s: a code redeemed under another port: %d", redirect, status)
		}
	}
}

// Everything but the port still matches exactly; non-loopback hosts and
// http://localhost (RFC 8252 §8.3) are refused, on the page, with no
// redirect.
func TestNativeLoopbackRefusals(t *testing.T) {
	r := newFlowRig(t).withNative()
	for _, redirect := range []string{
		"http://localhost:53682/callback",
		"http://evil.example:53682/callback",
		"http://127.0.0.2:53682/callback",
		"http://127.0.0.1.evil.example/callback",
		"https://127.0.0.1:53682/callback",
		"http://127.0.0.1:53682/callback/extra",
		"http://127.0.0.1:53682/other",
		"http://127.0.0.1:53682/callback?x=1",
		"http://127.0.0.1:53682/callback#frag",
		"http://user@127.0.0.1:53682/callback",
		"http://127.0.0.1:/callback",
		"http://127.0.0.1:0/callback",
		"http://127.0.0.1:99999/callback",
		"http://127.0.0.1:abc/callback",
		"http://[::1]:53682/other",
	} {
		resp := r.login(nativeParams(redirect, nil), "alice", testPassword)
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
			t.Fatalf("%s: %d %s", redirect, resp.StatusCode, resp.Header.Get("Location"))
		}
	}

	// A browser client's loopback URI stays exact-match: no other port.
	browser, err := ParseClient("console=http://127.0.0.1:8080/cb")
	if err != nil {
		t.Fatal(err)
	}

	if err := r.idp.RegisterClient(browser); err != nil {
		t.Fatal(err)
	}

	v := authParams(map[string]string{"client_id": "console", "redirect_uri": "http://127.0.0.1:8081/cb"})
	if resp := r.login(v, "alice", testPassword); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a browser client matched another port: %d", resp.StatusCode)
	}
}

// A native client registers loopback IP literals only.
func TestNativeRegistration(t *testing.T) {
	for _, bad := range []string{"parley=native,http://localhost/callback", "parley=native,https://app.example/cb", "parley=native,http://127.0.0.1/*"} {
		if _, err := ParseClient(bad); err == nil {
			t.Fatalf("%s registered", bad)
		}
	}

	c, err := ParseClient("parley=native,http://127.0.0.1:8000/cb,http://[::1]/cb")
	if err != nil || !c.Native || len(c.RedirectURIs) != 2 {
		t.Fatalf("explicit URIs: %v %+v", err, c)
	}

	r := newFlowRig(t).withNative()
	got, _ := r.idp.client(nativeClient)
	if !got.Native || strings.Join(got.RedirectURIs, " ") != strings.Join(NativeDefaultRedirectURIs, " ") || got.origins() != nil {
		t.Fatalf("defaults: %+v", got)
	}

	// The native client's (absent) origins grant no CORS anywhere.
	if r.idp.allowedOrigin("http://127.0.0.1") {
		t.Fatal("a native client's redirect origin answered CORS")
	}
}

// A CLI's id_token names it in aud and azp, and carries the provider's
// own audience too, so the directory trusting this issuer under that
// audience accepts it; the browser client's aud stays a plain string.
func TestNativeAudience(t *testing.T) {
	r := newFlowRig(t).withNative()
	redirect := "http://127.0.0.1:5000/callback"
	resp := r.login(nativeParams(redirect, nil), "alice", testPassword)
	u, _ := url.Parse(resp.Header.Get("Location"))
	_, out, _ := r.redeem(grantForm(u.Query().Get("code"), map[string]string{"client_id": nativeClient, "redirect_uri": redirect}), "")
	claims := payloadOf(t, out["id_token"].(string))
	aud, _ := claims["aud"].([]any)
	if len(aud) != 2 || aud[0] != nativeClient || aud[1] != "statefs" || claims["azp"] != nativeClient {
		t.Fatalf("aud %v azp %v", claims["aud"], claims["azp"])
	}

	if out["access_token"] == nil || out["refresh_token"] != nil {
		t.Fatalf("response: %v", out)
	}
}
