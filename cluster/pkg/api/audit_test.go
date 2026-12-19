package api_test

// The change log names who made each change (audit.go): the caller, its
// seat, the credential kind and id behind its token, the token's jti and
// the tenant. No line holds a password, a key or a token.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// logBuffer is a slog JSON sink the server's goroutines can write to.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// lines answers the lines whose msg is what, as maps.
func (b *logBuffer) lines(t *testing.T, what string) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(strings.NewReader(b.text()))
	for sc.Scan() {
		var line map[string]any
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatalf("a log line is not JSON: %s", sc.Text())
		}

		if line["msg"] == what {
			out = append(out, line)
		}
	}

	return out
}

// one answers the single line whose msg is what.
func (b *logBuffer) one(t *testing.T, what string) map[string]any {
	t.Helper()
	got := b.lines(t, what)
	if len(got) != 1 {
		t.Fatalf("%d lines %q, want 1:\n%s", len(got), what, b.text())
	}

	return got[0]
}

// wantFields checks the caller and target fields of a change line.
func wantFields(t *testing.T, line map[string]any, want map[string]string) {
	t.Helper()
	for k, v := range want {
		got := fmt.Sprint(line[k])
		if v == "*" {
			if got == "" || got == "<nil>" || got == "unknown" {
				t.Fatalf("%s: %s is %q, want a value", line["msg"], k, got)
			}

			continue
		}

		if got != v {
			t.Fatalf("%s: %s = %q, want %q (line %v)", line["msg"], k, got, v, line)
		}
	}
}

func TestChangeLogNamesTheCaller(t *testing.T) {
	logs := &logBuffer{}
	ts, ids, _, _ := identityHarnessLogging(t, "", slog.New(slog.NewJSONHandler(logs, nil)))
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	const adminPW, bobPW, newPW = "admin-Secret-1", "bob-Secret-2", "new-Secret-3"
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","admin":{"username":"alice","password":"`+adminPW+`"}}`), "tenant")
	alice, _ := exchange(t, ts, `{"username":"alice","password":"`+adminPW+`"}`, http.StatusOK)

	// member added, by alice with a password.
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"bob","password":"`+bobPW+`"}`), "member")
	byAlice := map[string]string{"by": "alice", "by_seat": "*", "credential_kind": "password", "credential_id": "*", "jti": "*", "tenant": "acme"}
	line := logs.one(t, "member added")
	wantFields(t, line, byAlice)
	wantFields(t, line, map[string]string{"username": "bob"})

	// A key: its kind and its own authenticator id.
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", alice, `{"username":"alice","kind":"api_key","label":"k","caps":["read","write","own","manage"]}`)
	must(resp, "key")
	var key struct {
		Key           string `json:"key"`
		Authenticator struct {
			ID string `json:"id"`
		} `json:"authenticator"`
	}
	decode(t, resp, &key)
	aliceKey, _ := exchange(t, ts, `{"api_key":"`+key.Key+`"}`, http.StatusOK)

	// namespace created by bob (a seat), then by the operator.
	bob, _ := exchange(t, ts, `{"username":"bob","password":"`+bobPW+`"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"orders","display_name":"orders"}`), "orders")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"ops","display_name":"ops","scope":{"tenant":"acme"}}`), "ops")
	created := logs.lines(t, "namespace created")
	if len(created) != 2 {
		t.Fatalf("%d namespace created lines", len(created))
	}

	wantFields(t, created[0], map[string]string{"namespace": "orders", "by": "bob", "by_seat": "*", "credential_kind": "password", "tenant": "acme", "jti": "*"})
	wantFields(t, created[1], map[string]string{"namespace": "ops", "by": "operator", "by_seat": "", "credential_kind": "cluster_token", "credential_id": "", "tenant": "acme"})

	// grant set, grant kinds set and grant removed, by alice's key.
	byKey := map[string]string{"by": "alice", "credential_kind": "api_key", "credential_id": key.Authenticator.ID, "jti": "*", "tenant": "acme"}
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", aliceKey, `{"username":"carol","password":"c-Secret-4"}`), "carol")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/grants", aliceKey, `{"username":"carol","namespace":"orders","access":"write","kinds":["post.decision"]}`), "grant")
	for _, what := range []string{"grant set", "grant kinds set"} {
		line := logs.one(t, what)
		wantFields(t, line, byKey)
		wantFields(t, line, map[string]string{"username": "carol", "namespace": "orders"})
	}

	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/grants?username=carol&namespace=orders", aliceKey, ""), "revoke")
	line = logs.one(t, "grant removed")
	wantFields(t, line, byKey)
	wantFields(t, line, map[string]string{"username": "carol", "namespace": "orders"})

	// password set, by alice for bob.
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members/bob/password", alice, `{"password":"`+newPW+`"}`), "password")
	line = logs.one(t, "password set")
	wantFields(t, line, byAlice)
	wantFields(t, line, map[string]string{"username": "bob"})

	// A failed credential read names it unknown; the change is made.
	ids.tokenCredErr = errors.New("boom")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"dee","password":"d-Secret-5"}`), "dee")
	ids.tokenCredErr = nil
	added := logs.lines(t, "member added")
	wantFields(t, added[len(added)-1], map[string]string{"username": "dee", "by": "alice", "credential_kind": "unknown", "credential_id": "unknown"})

	// No line holds a secret.
	all := logs.text()
	for _, secret := range []string{adminPW, bobPW, newPW, "c-Secret-4", "d-Secret-5", key.Key, alice, bob, aliceKey, "op-token"} {
		if secret != "" && strings.Contains(all, secret) {
			t.Fatalf("the log holds a secret: %q", secret[:min(len(secret), 12)])
		}
	}
}
