package api_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/pkg/assertion"
)

// setKeyExpiry stamps ExpiresAt on the one authenticator of kind that
// username holds. The mint route will not write a short expiry, so the
// test reaches the row the way TestVerify_ExpiredKey_Invalid does.
func setKeyExpiry(t *testing.T, ids *fakeIdentity, username, kind string, exp time.Time) {
	t.Helper()
	n := 0
	for id, a := range ids.auths {
		if a.Username != username || a.Kind != kind {
			continue
		}
		a.ExpiresAt = &exp
		ids.auths[id] = a
		n++
	}
	if n != 1 {
		t.Fatalf("%s has %d %s authenticators, want 1", username, n, kind)
	}
}

func expiresInOf(t *testing.T, out map[string]any) int {
	t.Helper()
	v, ok := out["expires_in"].(float64)
	if !ok {
		t.Fatalf("expires_in missing: %v", out)
	}
	return int(v)
}

// aboutTwoMinutes is the window for a key stamped two minutes out.
// Truncation and the request itself take the answer a little under 120.
func aboutTwoMinutes(t *testing.T, got int) {
	t.Helper()
	if got < 60 || got > 180 {
		t.Fatalf("expires_in = %d, want about 120", got)
	}
}

func sessionMatchesExpiry(t *testing.T, ids *fakeIdentity, expiresIn int) {
	t.Helper()
	if len(ids.sessions) == 0 {
		t.Fatal("no session recorded")
	}
	last := ids.sessions[len(ids.sessions)-1]
	delta := last.ExpiresAt.Sub(time.Now().Add(time.Duration(expiresIn) * time.Second))
	if delta < -3*time.Second || delta > 3*time.Second {
		t.Fatalf("recorded expiry %s is %s from expires_in %d", last.ExpiresAt, delta, expiresIn)
	}
}

// tokenLife reads exp from the minted JWT. expires_in alone does not
// hold the life the token itself carries.
func tokenLife(t *testing.T, token string) time.Duration {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token is not a JWT: %q", token)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Exp == 0 {
		t.Fatal("token has no exp")
	}
	return time.Until(time.Unix(payload.Exp, 0))
}

func lifeMatches(t *testing.T, token string, expiresIn int) {
	t.Helper()
	got := int(tokenLife(t, token).Seconds())
	aboutTwoMinutes(t, got)
	if got < expiresIn-3 || got > expiresIn+3 {
		t.Fatalf("token exp is %ds, expires_in is %d", got, expiresIn)
	}
}

// expectUnrecorded is the 503 a client can retry: a code, Retry-After,
// and no token.
func expectUnrecorded(t *testing.T, ts *httptest.Server, body string) {
	t.Helper()
	resp := call(t, ts, http.MethodPost, "/auth/token", "", body)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", resp.StatusCode)
	}
	if got := resp.Header.Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	var out map[string]any
	decode(t, resp, &out)
	if out["code"] != "session_not_recorded" {
		t.Fatalf("code = %v, want session_not_recorded", out["code"])
	}
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "could not be recorded") {
		t.Fatalf("503 body: %v", out)
	}
	if _, ok := out["token"]; ok {
		t.Fatalf("503 body names a token: %v", out)
	}
}

// TestTokenEndsWhenItsKeyEnds: an API key with no expiry keeps
// ActingTokenTTL. The same key, stamped two minutes out, mints a token
// that ends with the key. The recorded session uses that same expiry.
func TestTokenEndsWhenItsKeyEnds(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"tokenlife-t","display_name":"T","admin":{"username":"tokenlife-admin","password":"pw"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
	admin, _ := exchange(t, ts, `{"username":"tokenlife-admin","password":"pw"}`, http.StatusOK)
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", admin,
		`{"username":"tokenlife-admin","kind":"api_key","label":"k"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("issue api key: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
	var issued struct {
		Key string `json:"key"`
	}
	decode(t, resp, &issued)

	_, full := exchange(t, ts, fmt.Sprintf(`{"api_key":%q}`, issued.Key), http.StatusOK)
	if got, want := expiresInOf(t, full), int(api.ActingTokenTTL.Seconds()); got != want {
		t.Fatalf("key with no expiry: expires_in = %d, want %d", got, want)
	}

	setKeyExpiry(t, ids, "tokenlife-admin", "api_key", time.Now().Add(2*time.Minute))
	tok, capped := exchange(t, ts, fmt.Sprintf(`{"api_key":%q}`, issued.Key), http.StatusOK)
	got := expiresInOf(t, capped)
	aboutTwoMinutes(t, got)
	lifeMatches(t, tok, got)
	sessionMatchesExpiry(t, ids, got)

	setKeyExpiry(t, ids, "tokenlife-admin", "api_key", time.Now().Add(200*time.Millisecond))
	before := len(ids.sessions)
	_, refused := exchange(t, ts, fmt.Sprintf(`{"api_key":%q}`, issued.Key), http.StatusUnauthorized)
	if msg, _ := refused["error"].(string); msg != "invalid credentials" {
		t.Fatalf("key already ending: %v", refused)
	}
	if len(ids.sessions) != before {
		t.Fatalf("a refused exchange recorded a session: %d to %d", before, len(ids.sessions))
	}
}

// TestActAsTokenEndsWhenItsKeyEnds: act_as uses the asserting key's
// expiry, the same cap as an ordinary exchange.
func TestActAsTokenEndsWhenItsKeyEnds(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "tokenlife-actas")
	setKeyExpiry(t, ids, "tokenlife-actas", "public_key", time.Now().Add(2*time.Minute))

	signed := assertion.Sign(priv, "tokenlife-actas", time.Now())
	tok, out := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target), http.StatusOK)
	got := expiresInOf(t, out)
	aboutTwoMinutes(t, got)
	lifeMatches(t, tok, got)
	sessionMatchesExpiry(t, ids, got)
}

// TestActAsRefusesAKeyThatEnded: the key still verifies, and the act_as
// exchange then refuses it because less than a second remains. A key
// that is already expired never reaches that line.
func TestActAsRefusesAKeyThatEnded(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "tokenlife-actas-ended")
	var keyID string
	n := 0
	for id, a := range ids.auths {
		if a.Username != "tokenlife-actas-ended" || a.Kind != "public_key" {
			continue
		}
		soon := time.Now().Add(900 * time.Millisecond)
		a.ExpiresAt = &soon
		a.LastUsedAt = nil
		ids.auths[id] = a
		keyID = id
		n++
	}
	if n != 1 {
		t.Fatalf("public keys: %d, want 1", n)
	}

	before := len(ids.sessions)
	signed := assertion.Sign(priv, "tokenlife-actas-ended", time.Now())
	_, refused := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target), http.StatusUnauthorized)
	if msg, _ := refused["error"].(string); msg != "invalid credentials" {
		t.Fatalf("ended key: %v", refused)
	}
	if ids.auths[keyID].LastUsedAt == nil {
		t.Fatal("the key was not accepted, so the refusal is not the end of the key")
	}
	if len(ids.sessions) != before {
		t.Fatalf("a refused act_as recorded a session: %d to %d", before, len(ids.sessions))
	}
}

// TestExchangeRefusedWhenTheIssueIsNotRecorded: a failed session log
// answers 503 and returns no token. The log does not grow.
func TestExchangeRefusedWhenTheIssueIsNotRecorded(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"tokenlife-rec-t","display_name":"T","admin":{"username":"tokenlife-rec","password":"pw"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
	if _, out := exchange(t, ts, `{"username":"tokenlife-rec","password":"pw"}`, http.StatusOK); out["token"] == "" {
		t.Fatal("password exchange minted no token")
	}

	ids.recordIssueErr = errors.New("disk")
	before := len(ids.sessions)
	expectUnrecorded(t, ts, `{"username":"tokenlife-rec","password":"pw"}`)
	if len(ids.sessions) != before {
		t.Fatalf("sessions grew on a failed record: %d to %d", before, len(ids.sessions))
	}
}

// TestActAsExchangeRefusedWhenTheIssueIsNotRecorded is the same refusal
// on the act_as mint.
func TestActAsExchangeRefusedWhenTheIssueIsNotRecorded(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "tokenlife-actas-rec")
	ids.recordIssueErr = errors.New("disk")
	before := len(ids.sessions)

	signed := assertion.Sign(priv, "tokenlife-actas-rec", time.Now())
	expectUnrecorded(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target))
	if len(ids.sessions) != before {
		t.Fatalf("sessions grew on a failed act_as record: %d to %d", before, len(ids.sessions))
	}
}
