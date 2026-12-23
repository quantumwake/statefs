package api_test

// The change log names who made each change (audit.go): the caller, its
// seat, the credential kind and id behind its token, the token's jti and
// the tenant. No line holds a password, a key or a token.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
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

func TestChangeLogNamesTheSponsor(t *testing.T) {
	logs := &logBuffer{}
	ts, _, _, _ := identityHarnessLogging(t, "", slog.New(slog.NewJSONHandler(logs, nil)))
	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","admin":{"username":"alice","password":"admin-Secret-1"}}`)
	if resp.StatusCode/100 != 2 {
		t.Fatalf("tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	alice, _ := exchange(t, ts, `{"username":"alice","password":"admin-Secret-1"}`, http.StatusOK)
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"scout","kind":"agent","sponsor":"me"}`)
	var out map[string]any
	decode(t, resp, &out)
	if resp.StatusCode/100 != 2 {
		t.Fatalf("member: %d %v", resp.StatusCode, out)
	}

	member, _ := out["member"].(map[string]any)
	if member["is_admin"] == true || member["sponsor"] != "alice" {
		t.Fatalf("answer: %v", member)
	}

	line := logs.one(t, "member added")
	wantFields(t, line, map[string]string{"username": "scout", "sponsor": "alice"})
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

// bothCall sends the cluster token and a bearer together.
func bothCall(t *testing.T, ts *httptest.Server, method, path, bearer, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("X-Cluster-Token", "op-token")
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// The review's cases: the exact seat, a missing token row, the operator
// with a stray bearer, a hash, a refused removal, the operator's tenant,
// both credentials, a namespace made by a refused request, and the text
// handler that production uses.
func TestChangeLogEdges(t *testing.T) {
	logs := &logBuffer{}
	ts, ids, _, _ := identityHarnessLogging(t, "", slog.New(slog.NewJSONHandler(logs, nil)))
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","admin":{"username":"alice","password":"a-Secret-1"}}`), "acme")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","admin":{"username":"olga","password":"o-Secret-1"}}`), "other")
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a-Secret-1"}`, http.StatusOK)
	aliceSeat := ""
	for _, m := range ids.memberships {
		if m.Username == "alice" {
			aliceSeat = m.ID
		}
	}

	// The exact seat, not only "a value".
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"bob","password":"b-Secret-2"}`), "bob")
	wantFields(t, logs.one(t, "member added"), map[string]string{"caller_kind": "seat", "by_seat": aliceSeat})

	// A token with no issue row: the credential is unknown, and a warning says so.
	saved := ids.sessions
	ids.sessions = nil
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"cy","password":"c-Secret-3"}`), "cy")
	ids.sessions = saved
	added := logs.lines(t, "member added")
	wantFields(t, added[len(added)-1], map[string]string{"username": "cy", "credential_kind": "unknown", "credential_id": "unknown"})
	if len(logs.lines(t, "change log: no credential for the token")) != 1 {
		t.Fatal("a missing token row is not warned")
	}

	// The operator with a stray bearer on a tenant route: the operator, with no jti.
	must(bothCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=acme", alice, `{"username":"dee","password":"d-Secret-4"}`), "dee")
	added = logs.lines(t, "member added")
	wantFields(t, added[len(added)-1], map[string]string{"username": "dee", "caller_kind": "operator", "by": "operator", "jti": "", "credential_kind": "cluster_token"})

	// A seat named operator is still a seat.
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"operator","password":"op-Secret-5","is_admin":true}`), "operator seat")
	opSeat, _ := exchange(t, ts, `{"username":"operator","password":"op-Secret-5"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", opSeat, `{"username":"eve","password":"e-Secret-6"}`), "eve")
	added = logs.lines(t, "member added")
	wantFields(t, added[len(added)-1], map[string]string{"username": "eve", "caller_kind": "seat", "by": "operator", "credential_kind": "password"})

	// A password set logs no hash.
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members/bob/password", alice, `{"password":"n-Secret-7"}`), "password")
	row, _, _ := ids.PasswordOf(context.Background(), "bob")
	if row.Hash == "" || strings.Contains(logs.text(), row.Hash) {
		t.Fatalf("the log holds the password hash (hash %d bytes)", len(row.Hash))
	}

	// A removal that removes nothing is not logged.
	before := len(logs.lines(t, "grant removed"))
	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/grants?username=bob&namespace=nothing", alice, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("an unknown grant: %d", resp.StatusCode)
	}

	if len(logs.lines(t, "grant removed")) != before {
		t.Fatal("a refused removal is logged as a removal")
	}

	// The operator's namespace: the tenant of ?tenant=, never the scope's.
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"a2","display_name":"a2","scope":{"tenant":"other"}}`), "a2")
	created := logs.lines(t, "namespace created")
	wantFields(t, created[len(created)-1], map[string]string{"namespace": "a2", "tenant": "acme", "caller_kind": "operator"})

	// The cluster token and a bearer together: the bearer, authorised by the operator.
	bob, _ := exchange(t, ts, `{"username":"bob","password":"n-Secret-7"}`, http.StatusOK)
	must(bothCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"c1","display_name":"c1"}`), "c1")
	created = logs.lines(t, "namespace created")
	wantFields(t, created[len(created)-1], map[string]string{"namespace": "c1", "by": "bob", "caller_kind": "seat", "authorized_by": "cluster_token"})

	// A request refused after the claim still made the namespace: it is logged.
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"d1","display_name":"dup"}`), "d1")
	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"d2","display_name":"dup"}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("a second dup: %d", resp.StatusCode)
	}

	created = logs.lines(t, "namespace created")
	wantFields(t, created[len(created)-1], map[string]string{"namespace": "d2", "by": "bob"})
}

// The text handler of production (cmd/statefs-node-cluster) writes one
// line for each change, with each value quoted or escaped.
func TestChangeLogTextLines(t *testing.T) {
	var buf logBuffer
	ts, _, _, _ := identityHarnessLogging(t, "", slog.New(slog.NewTextHandler(&buf, nil)))
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","admin":{"username":"alice","password":"a-Secret-1"}}`); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}

	alice, _ := exchange(t, ts, `{"username":"alice","password":"a-Secret-1"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"bob","password":"b-Secret-2"}`); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}

	lines := 0
	for _, line := range strings.Split(strings.TrimSpace(buf.text()), "\n") {
		if strings.Contains(line, `msg="member added"`) {
			lines++
			for _, key := range []string{"caller_kind=seat", "by=alice", "credential_kind=password", "tenant=acme", "username=bob"} {
				if !strings.Contains(line, key) {
					t.Fatalf("no %s in %s", key, line)
				}
			}
		}
	}

	if lines != 1 {
		t.Fatalf("%d member added lines", lines)
	}
}

// junkCall sends a wrong cluster token beside a bearer.
func junkCall(t *testing.T, ts *httptest.Server, method, path, bearer, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("X-Cluster-Token", "not-the-token")
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// The re-review's cases: a signed bearer that names no seat, a wrong
// cluster token beside a bearer, no authorized_by on an ordinary line, and
// the operator's ?tenant= that names no tenant.
func TestChangeLogBearersAndTenants(t *testing.T) {
	logs := &logBuffer{}
	ts, _, _, _ := identityHarnessLogging(t, "", slog.New(slog.NewJSONHandler(logs, nil)))
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","admin":{"username":"alice","password":"a-Secret-1"}}`); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}

	alice, _ := exchange(t, ts, `{"username":"alice","password":"a-Secret-1"}`, http.StatusOK)
	last := func() map[string]any {
		t.Helper()
		created := logs.lines(t, "namespace created")
		if len(created) == 0 {
			t.Fatal("no namespace created line")
		}

		return created[len(created)-1]
	}

	// An ordinary seat line has no authorized_by.
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", alice, `{"namespace":"n1","display_name":"n1"}`); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}

	if _, ok := last()["authorized_by"]; ok {
		t.Fatal("an ordinary seat line says authorized_by")
	}

	// A wrong cluster token beside a bearer authorises nothing.
	if resp := junkCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", alice, `{"namespace":"n2","display_name":"n2"}`); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}

	if line := last(); line["namespace"] != "n2" || line["authorized_by"] != nil {
		t.Fatalf("a wrong cluster token: %v", line)
	}

	// A signed bearer that names no seat is named by its sub.
	minter := auth.NewJWT([]byte("test-secret"), nil)
	bare, err := minter.Mint(auth.Claims{"sub": "breakglass", "tenant": "acme"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bare, `{"namespace":"legacy1","display_name":"legacy1"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("a bare bearer: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	wantFields(t, last(), map[string]string{"namespace": "legacy1", "caller_kind": "bearer", "by": "breakglass", "credential_kind": "unknown", "tenant": "acme"})

	// The operator's ?tenant= that names no tenant: no tenant in the line.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=nope", `{"namespace":"n3","display_name":"n3"}`); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}

	wantFields(t, last(), map[string]string{"namespace": "n3", "caller_kind": "operator", "tenant": ""})
}
