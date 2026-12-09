package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// seen is one request a recording directory received.
type seen struct {
	Method, Path, Query string
	Token               string
	Body                map[string]any
}

// recordingDirectory answers every request with status and body, and
// records what it was sent.
type recordingDirectory struct {
	mu     sync.Mutex
	seen   []seen
	status int
	body   string
}

func (d *recordingDirectory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)

	d.mu.Lock()
	d.seen = append(d.seen, seen{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("X-Cluster-Token"), body})
	status, answer := d.status, d.body
	d.mu.Unlock()

	if status == 0 {
		status = http.StatusOK
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, answer)
}

// answer sets what the next requests are answered.
func (d *recordingDirectory) answer(status int, body string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.status, d.body = status, body
}

func (d *recordingDirectory) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.seen)
}

func (d *recordingDirectory) last(t *testing.T) seen {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.seen) == 0 {
		t.Fatal("the directory received no request")
	}

	return d.seen[len(d.seen)-1]
}

// TestDirectoryAPI_RequestShapes: each directory wrapper sends the method,
// path, query and body the directory's routes expect, carries the cluster
// token, and decodes the answer into its result.
func TestDirectoryAPI_RequestShapes(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		answer string
		call   func(c *Client) (any, error)
		want   seen
		result any
	}{
		{"resolve places and names the primary",
			`{"namespace":"orders","node_id":"g1","base_url":"http://g1","primary":{"base_url":"http://g1-0"}}`,
			func(c *Client) (any, error) { return c.Resolve(ctx, "orders") },
			seen{Method: "POST", Path: "/api/v1/cluster/resolve/orders"},
			Target{Namespace: "orders", NodeID: "g1", BaseURL: "http://g1", Primary: "http://g1-0"}},
		{"groups", `[{"node_id":"g1","status":"ACTIVE"}]`,
			func(c *Client) (any, error) { return c.Groups(ctx) },
			seen{Method: "GET", Path: "/api/v1/cluster/nodes"},
			[]GroupInfo{{NodeID: "g1", Status: "ACTIVE"}}},
		{"group instances escapes the group id", `{"node_id":"g/1","term":4,"instances":[{"instance_id":"g1-0","role":"PRIMARY","written_total":9}]}`,
			func(c *Client) (any, error) { return c.GroupInstances(ctx, "g/1") },
			seen{Method: "GET", Path: "/api/v1/cluster/groups/g%2F1/instances"},
			GroupInstancesView{NodeID: "g/1", Term: 4, Instances: []GroupMember{{ID: "g1-0", Role: "PRIMARY", WrittenTotal: 9}}}},
		{"group namespaces", `{"namespaces":[{"namespace":"orders","sized":true,"rows":3}]}`,
			func(c *Client) (any, error) { return c.GroupNamespaces(ctx, "g1") },
			seen{Method: "GET", Path: "/api/v1/cluster/groups/g1/namespaces"},
			[]NamespaceInfo{{Namespace: "orders", Sized: true, Rows: 3}}},
		{"set durability", `{}`,
			func(c *Client) (any, error) { return nil, c.SetDurability(ctx, "orders", "sync") },
			seen{Method: "POST", Path: "/api/v1/cluster/namespaces/orders/durability", Body: map[string]any{"mode": "sync"}},
			nil},
		{"create namespace: the server names it", `{"namespace":"0b4c"}`,
			func(c *Client) (any, error) { return c.CreateNamespace(ctx, "", map[string]any{"firm": "x"}) },
			seen{Method: "POST", Path: "/api/v1/cluster/namespaces",
				Body: map[string]any{"namespace": "", "scope": map[string]any{"firm": "x"}, "durability": ""}},
			"0b4c"},
		{"create namespace with a durability floor", `{"namespace":"orders"}`,
			func(c *Client) (any, error) { return c.CreateNamespaceDurable(ctx, "orders", nil, "sync") },
			seen{Method: "POST", Path: "/api/v1/cluster/namespaces",
				Body: map[string]any{"namespace": "orders", "scope": nil, "durability": "sync"}},
			"orders"},
		{"namespace meta", `{"namespace":"orders","node_id":"g1","cordoned":true}`,
			func(c *Client) (any, error) { return c.NamespaceMetaOf(ctx, "orders") },
			seen{Method: "GET", Path: "/api/v1/cluster/namespaces/orders"},
			NamespaceMeta{Namespace: "orders", NodeID: "g1", Cordoned: true}},
		{"find namespaces by scope", `{"namespaces":[{"namespace":"orders"}]}`,
			func(c *Client) (any, error) { return c.FindNamespaces(ctx, map[string]any{"firm": "x y"}, 5) },
			seen{Method: "GET", Path: "/api/v1/cluster/namespaces", Query: "limit=5&scope=%7B%22firm%22%3A%22x+y%22%7D"},
			[]NamespaceMeta{{Namespace: "orders"}}},
		{"enrich scope", `{"namespace":"orders","scope":{"firm":"x","user":"u1"}}`,
			func(c *Client) (any, error) { return c.EnrichScope(ctx, "orders", map[string]any{"user": "u1"}) },
			seen{Method: "PATCH", Path: "/api/v1/cluster/namespaces/orders", Body: map[string]any{"scope": map[string]any{"user": "u1"}}},
			NamespaceMeta{Namespace: "orders", Scope: map[string]any{"firm": "x", "user": "u1"}}},
		{"delete namespace answers the fan-out", `{"members":{"g1-0":"cordoned","g1-1":"unreachable"}}`,
			func(c *Client) (any, error) { return c.DeleteNamespace(ctx, "orders") },
			seen{Method: "DELETE", Path: "/api/v1/cluster/namespaces/orders"},
			map[string]string{"g1-0": "cordoned", "g1-1": "unreachable"}},
		{"cordon", `{}`,
			func(c *Client) (any, error) { return nil, c.Cordon(ctx, "orders", true) },
			seen{Method: "POST", Path: "/api/v1/cluster/namespaces/orders/cordon"}, nil},
		{"uncordon", `{}`,
			func(c *Client) (any, error) { return nil, c.Cordon(ctx, "orders", false) },
			seen{Method: "POST", Path: "/api/v1/cluster/namespaces/orders/uncordon"}, nil},
		{"mint invitation", `{"token":"in_abc","enroll_url":"http://d/enroll","invitation":{"id":"inv1"}}`,
			func(c *Client) (any, error) {
				tok, u, inv, err := c.MintInvitation(ctx, Invitation{Kind: "agent", Caps: []string{"read"}})
				return []any{tok, u, inv["id"]}, err
			},
			seen{Method: "POST", Path: "/api/v1/tenant/invitations", Body: map[string]any{"kind": "agent", "caps": []any{"read"}}},
			[]any{"in_abc", "http://d/enroll", "inv1"}},
		{"list invitations", `{"invitations":[{"id":"inv1"}]}`,
			func(c *Client) (any, error) { return c.Invitations(ctx) },
			seen{Method: "GET", Path: "/api/v1/tenant/invitations"},
			[]map[string]any{{"id": "inv1"}}},
		{"revoke invitation", `{}`,
			func(c *Client) (any, error) { return nil, c.RevokeInvitation(ctx, "inv1") },
			seen{Method: "DELETE", Path: "/api/v1/tenant/invitations/inv1"}, nil},
		{"grant", `{}`,
			func(c *Client) (any, error) { return nil, c.GrantNamespace(ctx, "bob", "orders", "write") },
			seen{Method: "POST", Path: "/api/v1/tenant/grants", Body: map[string]any{"username": "bob", "namespace": "orders", "access": "write"}}, nil},
		{"revoke escapes its query", `{}`,
			func(c *Client) (any, error) { return nil, c.RevokeNamespace(ctx, "bob&admin=1", "orders") },
			seen{Method: "DELETE", Path: "/api/v1/tenant/grants", Query: "username=bob%26admin%3D1&namespace=orders"}, nil},
		{"tenants", `{"tenants":[{"slug":"acme","display_name":"Acme"}]}`,
			func(c *Client) (any, error) { return c.Tenants(ctx) },
			seen{Method: "GET", Path: "/api/v1/cluster/tenants"},
			[]Tenant{{Slug: "acme", DisplayName: "Acme"}}},
		{"create tenant with its first admin", `{"slug":"acme"}`,
			func(c *Client) (any, error) { return c.CreateTenant(ctx, "acme", "Acme", "root", "pw") },
			seen{Method: "POST", Path: "/api/v1/cluster/tenants",
				Body: map[string]any{"slug": "acme", "display_name": "Acme", "admin": map[string]any{"username": "root", "password": "pw"}}},
			map[string]any{"slug": "acme"}},
		{"create tenant without an admin", `{"slug":"acme"}`,
			func(c *Client) (any, error) { return c.CreateTenant(ctx, "acme", "Acme", "", "") },
			seen{Method: "POST", Path: "/api/v1/cluster/tenants", Body: map[string]any{"slug": "acme", "display_name": "Acme"}},
			map[string]any{"slug": "acme"}},
		{"delete tenant escapes the slug", `{}`,
			func(c *Client) (any, error) { return nil, c.DeleteTenant(ctx, "a/b") },
			seen{Method: "DELETE", Path: "/api/v1/cluster/tenants/a%2Fb"}, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &recordingDirectory{body: tc.answer}
			srv := httptest.NewServer(d)
			defer srv.Close()

			got, err := tc.call(New(srv.URL+"/", "cluster-token", nil))
			if err != nil {
				t.Fatal(err)
			}

			req := d.last(t)
			if req.Token != "cluster-token" {
				t.Fatalf("X-Cluster-Token = %q", req.Token)
			}

			req.Token = ""
			if !reflect.DeepEqual(req, tc.want) {
				t.Fatalf("sent  %+v\nwant  %+v", req, tc.want)
			}

			if tc.result != nil && !reflect.DeepEqual(got, tc.result) {
				t.Fatalf("result %#v\nwant   %#v", got, tc.result)
			}
		})
	}
}

// TestDirectoryAPI_Refusals: a refusal answers an error that carries the
// status and the directory's message, so the Is* helpers can branch on it;
// a token minted with a passphrase answers ErrPassphraseRequired, the
// signal to prompt and retry; with no directory configured nothing is sent.
func TestDirectoryAPI_Refusals(t *testing.T) {
	ctx := context.Background()
	d := &recordingDirectory{status: http.StatusNotFound, body: `no such namespace`}
	srv := httptest.NewServer(d)
	defer srv.Close()
	c := New(srv.URL, "tok", nil)

	_, err := c.NamespaceMetaOf(ctx, "gone")
	if !IsNotFound(err) || !strings.Contains(err.Error(), "no such namespace") {
		t.Fatalf("GET refusal: %v", err)
	}

	err = c.Cordon(ctx, "gone", true)
	if !IsNotFound(err) || IsConflict(err) || IsRefused(err) {
		t.Fatalf("POST refusal: %v", err)
	}

	if _, err := c.Resolve(ctx, "gone"); !IsNotFound(err) || !strings.HasPrefix(err.Error(), "resolve gone:") {
		t.Fatalf("resolve refusal: %v", err)
	}

	d.answer(http.StatusConflict, `{"code":"slug_taken"}`)
	if _, err := c.CreateTenant(ctx, "acme", "Acme", "", ""); !IsConflict(err) {
		t.Fatalf("409: %v", err)
	}

	d.answer(http.StatusUnauthorized, `{"code":"passphrase_required","error":"this token needs its passphrase"}`)
	_, err = c.Redeem(ctx, Redemption{Token: "en_abc", PublicKey: "pk"})
	if !errors.Is(err, ErrPassphraseRequired) || !IsUnauthenticated(err) {
		t.Fatalf("passphrase refusal: %v", err)
	}

	d.answer(http.StatusUnauthorized, `{"code":"token_spent"}`)
	if _, err = c.Redeem(ctx, Redemption{Token: "en_abc", PublicKey: "pk"}); errors.Is(err, ErrPassphraseRequired) || !IsRefused(err) {
		t.Fatalf("a spent token is not a passphrase prompt: %v", err)
	}

	sent := d.count()
	none := New("", "tok", nil)
	for name, call := range map[string]func() error{
		"resolve":   func() error { _, err := none.Resolve(ctx, "ns"); return err },
		"groups":    func() error { _, err := none.Groups(ctx); return err },
		"instances": func() error { _, err := none.GroupInstances(ctx, "g1"); return err },
		"ns list":   func() error { _, err := none.GroupNamespaces(ctx, "g1"); return err },
		"write":     func() error { return none.SetDurability(ctx, "ns", "sync") },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "no directory URL") {
			t.Fatalf("%s with no directory: %v", name, err)
		}
	}

	if d.count() != sent {
		t.Fatal("a call with no directory configured reached a server")
	}
}

// TestRedeem_ShapesTheEnrollment: an invitation without a proof of
// possession is refused before anything is sent (a reusable token would
// otherwise mint a principal for any key); empty fields stay out of the
// body; Enroll answers the authenticator record.
func TestRedeem_ShapesTheEnrollment(t *testing.T) {
	ctx := context.Background()
	d := &recordingDirectory{body: `{"authenticator":{"id":"auth1","alg":"ed25519"}}`}
	srv := httptest.NewServer(d)
	defer srv.Close()
	c := New(srv.URL, "", nil)

	for name, r := range map[string]Redemption{
		"no token":               {PublicKey: "pk"},
		"no public key":          {Token: "en_abc"},
		"invitation, no proof":   {Token: "in_abc", PublicKey: "pk"},
		"invitation, blank only": {Token: "in_abc", PublicKey: "pk", Username: "bot"},
	} {
		if _, err := c.Redeem(ctx, r); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}

	if _, err := c.Enroll(ctx, "", "pk", "", "", nil); err == nil {
		t.Fatal("enroll without a token accepted")
	}

	if d.count() != 0 {
		t.Fatalf("%d refused redemptions reached the directory", d.count())
	}

	rec, err := c.Enroll(ctx, "en_abc", "pk", "", "laptop", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}

	if rec["id"] != "auth1" {
		t.Fatalf("authenticator = %v", rec)
	}

	want := map[string]any{"token": "en_abc", "public_key": "pk", "label": "laptop", "caps": []any{"read"}}
	if got := d.last(t); got.Method != "POST" || got.Path != "/auth/enroll" || !reflect.DeepEqual(got.Body, want) {
		t.Fatalf("sent %+v, want body %v", got, want)
	}

	if _, err := c.Redeem(ctx, Redemption{Token: "in_abc", PublicKey: "pk", Proof: "sig", Username: "bot", Passphrase: "pp", Alg: "ed25519"}); err != nil {
		t.Fatal(err)
	}

	want = map[string]any{"token": "in_abc", "public_key": "pk", "label": "", "proof": "sig", "username": "bot", "passphrase": "pp", "alg": "ed25519"}
	if got := d.last(t).Body; !reflect.DeepEqual(got, want) {
		t.Fatalf("invitation body %v, want %v", got, want)
	}
}

// TestDirectoryError_CodeAndSignup: callers read the machine code and the
// sign-up policy through a wrapped error.
func TestDirectoryError_CodeAndSignup(t *testing.T) {
	err := fmt.Errorf("sign up: %w", &DirectoryError{Status: 403, Code: "signup_closed", Message: "sign-up is by invitation", Signup: "invite"})
	if DirectoryCode(err) != "signup_closed" || DirectorySignup(err) != "invite" {
		t.Fatalf("code %q signup %q", DirectoryCode(err), DirectorySignup(err))
	}

	if !strings.Contains(err.Error(), "HTTP 403 signup_closed: sign-up is by invitation") {
		t.Fatalf("message %q", err)
	}

	plain := &DirectoryError{Status: 502, Message: "bad gateway"}
	if plain.Error() != "directory answered HTTP 502: bad gateway" {
		t.Fatalf("uncoded message %q", plain.Error())
	}

	other := errors.New("dial tcp: refused")
	if DirectoryCode(other) != "" || DirectorySignup(other) != "" {
		t.Fatal("a transport error carries a directory code")
	}
}

// TestAppender_SyncSessionAndRefusals: Appender places the namespace (the
// operator plane resolves), every append of a WithSync session asks for
// sync durability, a 202 is the distinct "leader-durable only" answer, and
// a plain refusal is returned with its status, not retried.
func TestAppender_SyncSessionAndRefusals(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var durability []string
	status := http.StatusAccepted
	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		durability = append(durability, r.Header.Get("X-Durability"))
		code := status
		mu.Unlock()
		if r.URL.Path != "/api/v1/state/orders" || r.Method != http.MethodPost {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
			return
		}

		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"error":"namespace is cordoned"}`)
	}))
	defer member.Close()

	d := &recordingDirectory{body: fmt.Sprintf(`{"node_id":"g1","base_url":%q}`, member.URL)}
	dir := httptest.NewServer(d)
	defer dir.Close()
	c := New(dir.URL, "cluster-token", nil)

	app, err := c.Appender(ctx, "orders", WithSync())
	if err != nil {
		t.Fatal(err)
	}

	if got := d.last(t); got.Method != "POST" || got.Path != "/api/v1/cluster/resolve/orders" {
		t.Fatalf("an operator Appender must place through resolve, sent %+v", got)
	}

	recs := []types.Record{{"i": 1}}
	if _, err := app.Append(ctx, recs); !errors.Is(err, ErrDurabilityNotConfirmed) {
		t.Fatalf("202 answered %v, want ErrDurabilityNotConfirmed", err)
	}

	mu.Lock()
	status = http.StatusLocked
	mu.Unlock()
	_, err = app.Append(ctx, recs)
	if !IsRefused(err) || !strings.Contains(err.Error(), "cordoned") {
		t.Fatalf("423 answered %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(durability) != 2 || durability[0] != "sync" || durability[1] != "sync" {
		t.Fatalf("X-Durability per append = %v; a refusal must not be retried", durability)
	}

	// A group with no reachable member: no session at all.
	d.answer(http.StatusOK, `{"node_id":"g1"}`)
	if _, err := New(dir.URL, "cluster-token", nil).Appender(ctx, "orders"); err == nil || !strings.Contains(err.Error(), "no reachable member") {
		t.Fatalf("memberless group: %v", err)
	}
}
