package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// getProviders fetches GET /auth/providers with no Authorization.
func getProviders(t *testing.T, base string) (*http.Response, map[string]any) {
	t.Helper()
	resp, err := http.Get(base + "/auth/providers")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}

	return resp, body
}

// The route is open, cacheable, and lists the trust file's public client.
func TestProvidersListsThePublicClient(t *testing.T) {
	rig := newIDTokenRigWith(t, func(c *auth.OIDCIssuer) {
		c.Public = &auth.OIDCPublicClient{ClientID: "statefs", Scope: "openid profile email offline_access"}
	})

	resp, body := getProviders(t, rig.ts.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}

	if cc := resp.Header.Get("Cache-Control"); cc != "public, max-age=300" {
		t.Errorf("Cache-Control %q", cc)
	}

	list, _ := body["providers"].([]any)
	if len(list) != 1 {
		t.Fatalf("providers %v, want one", body["providers"])
	}

	want := map[string]any{"issuer": rig.iss, "client_id": "statefs", "label": auth.DefaultPublicLabel,
		"scope": "openid profile email offline_access"}
	got, _ := list[0].(map[string]any)
	if len(got) != len(want) {
		t.Fatalf("provider %v, want exactly %v", got, want)
	}

	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
}

// No public block (or no trust file at all): an empty list, never null.
func TestProvidersEmptyWithoutAPublicBlock(t *testing.T) {
	rig := newIDTokenRig(t)
	_, body := getProviders(t, rig.ts.URL)
	if list, ok := body["providers"].([]any); !ok || len(list) != 0 {
		t.Fatalf("providers %#v, want []", body["providers"])
	}

	ts, _, _, _ := identityHarnessWithConsole(t, "")
	_, body = getProviders(t, ts.URL)
	if list, ok := body["providers"].([]any); !ok || len(list) != 0 {
		t.Fatalf("no trust file: providers %#v, want []", body["providers"])
	}
}
