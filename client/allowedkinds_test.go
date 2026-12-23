package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// kindsDirectory answers the ticket route with the given JSON tail after
// the ticket and expiry, and counts the mints.
func kindsDirectory(t *testing.T, tail string) (*Client, *atomic.Int64) {
	t.Helper()
	var mints atomic.Int64
	raw := mintTestTicket(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/ticket" || r.URL.Query().Get("verbs") != "write" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("request = %s %s %q", r.Method, r.URL, r.Header.Get("Authorization"))
		}

		mints.Add(1)
		exp := time.Now().Add(5 * time.Minute).Unix()
		_, _ = w.Write([]byte(`{"ticket":"` + raw + `","verbs":["write"],"exp":` + itoa(exp) + tail + `}`))
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "", nil)
	c.Bearer = "tok"
	return c, &mints
}

func TestWriteKinds(t *testing.T) {
	cases := []struct {
		name, tail string
		kinds      []string
		limited    bool
	}{
		{"no rules", ``, nil, false},
		{"a list", `,"kinds":["post.comment","post.claim"]`, []string{"post.comment", "post.claim"}, true},
		{"no kind at all", `,"kinds":[]`, []string{}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, mints := kindsDirectory(t, tc.tail)
			for range 2 {
				kinds, limited, err := c.WriteKinds(context.Background(), "ns")
				if err != nil || limited != tc.limited || !reflect.DeepEqual(kinds, tc.kinds) {
					t.Fatalf("WriteKinds = %#v, %v, %v; want %#v, %v", kinds, limited, err, tc.kinds, tc.limited)
				}
			}

			if mints.Load() != 1 {
				t.Fatalf("mints = %d, want 1: the second call uses the cached ticket", mints.Load())
			}
		})
	}
}

func TestWriteKindsFromTheDiskCache(t *testing.T) {
	for _, tail := range []string{``, `,"kinds":[]`, `,"kinds":["a"]`} {
		first, mints := kindsDirectory(t, tail)
		first.Cache = NewDiskCache(t.TempDir(), "me")
		wantKinds, wantLimited, err := first.WriteKinds(context.Background(), "ns")
		if err != nil {
			t.Fatal(err)
		}

		next := New(first.Directory, "", nil)
		next.Bearer, next.Cache = "tok", first.Cache
		kinds, limited, err := next.WriteKinds(context.Background(), "ns")
		if err != nil || limited != wantLimited || !reflect.DeepEqual(kinds, wantKinds) {
			t.Fatalf("%q: next process = %#v, %v, %v; want %#v, %v", tail, kinds, limited, err, wantKinds, wantLimited)
		}

		if mints.Load() != 1 {
			t.Fatalf("%q: mints = %d, want 1", tail, mints.Load())
		}
	}
}

// A ticket that an earlier version of this client kept has no kinds. It
// still signs, but it does not answer "no rules".
func TestWriteKindsDoesNotTrustAnOldCacheEntry(t *testing.T) {
	c, mints := kindsDirectory(t, `,"kinds":["a"]`)
	c.Cache = NewDiskCache(t.TempDir(), "me")
	exp := time.Now().Add(5 * time.Minute)
	c.cachePut(c.ticketKey("ns", "write"), []byte(`{"ticket":"old","exp":`+itoa(exp.Unix())+`}`), exp)

	raw, err := c.grantTicket(context.Background(), "ns", "write")
	if err != nil || raw != "old" || mints.Load() != 0 {
		t.Fatalf("grantTicket = %q, %v, mints %d; want the held ticket", raw, err, mints.Load())
	}

	kinds, limited, err := c.WriteKinds(context.Background(), "ns")
	if err != nil || !limited || !reflect.DeepEqual(kinds, []string{"a"}) || mints.Load() != 1 {
		t.Fatalf("WriteKinds = %#v, %v, %v, mints %d", kinds, limited, err, mints.Load())
	}
}

func TestWriteKindsWithoutTickets(t *testing.T) {
	kinds, limited, err := New("http://127.0.0.1:1", "", nil).WriteKinds(context.Background(), "ns")
	if kinds != nil || limited || err != nil {
		t.Fatalf("no credential: %v, %v, %v", kinds, limited, err)
	}

	d := &recordingDirectory{}
	d.answer(http.StatusNotFound, `{"error":"ticket minting not enabled"}`)
	srv := httptest.NewServer(d)
	defer srv.Close()
	c := New(srv.URL, "", nil)
	c.Bearer = "tok"
	if _, limited, err := c.WriteKinds(context.Background(), "ns"); limited || err != nil {
		t.Fatalf("minting off: %v, %v", limited, err)
	}

	d.answer(http.StatusForbidden, `{"error":"this namespace is shared by grant (no grant covers write)"}`)
	c = New(srv.URL, "", nil)
	c.Bearer = "tok"
	if _, _, err := c.WriteKinds(context.Background(), "ns"); !IsRefused(err) {
		t.Fatalf("no write access: err = %v", err)
	}
}

func TestAllowedKindsRoutes(t *testing.T) {
	d := &recordingDirectory{}
	srv := httptest.NewServer(d)
	defer srv.Close()
	c := New(srv.URL, "cluster", nil)
	c.Bearer = "tok"
	ctx := context.Background()

	d.answer(http.StatusOK, `{"namespace":"a/b","node_id":"g","allowed_kinds":{"everyone":["x"],"by_grant":[]}}`)
	rules, err := c.AllowedKinds(ctx, "a/b")
	if err != nil || !reflect.DeepEqual(rules, &AllowedKinds{Everyone: []string{"x"}, ByGrant: []string{}}) {
		t.Fatalf("AllowedKinds = %#v, %v", rules, err)
	}

	d.answer(http.StatusOK, `{"namespace":"a/b","node_id":"g"}`)
	if rules, err = c.AllowedKinds(ctx, "a/b"); rules != nil || err != nil {
		t.Fatalf("no rules: %#v, %v", rules, err)
	}

	d.answer(http.StatusNotFound, `{"error":"namespace not pinned"}`)
	if _, err = c.AllowedKinds(ctx, "a/b"); !IsNotFound(err) {
		t.Fatalf("missing: %v", err)
	}

	d.answer(http.StatusOK, `{"namespace":"a/b","allowed_kinds":null}`)
	if err := c.SetAllowedKinds(ctx, "a/b", AllowedKinds{Everyone: []string{"x"}, ByGrant: []string{}}); err != nil {
		t.Fatal(err)
	}

	if err := c.ClearAllowedKinds(ctx, "a/b"); err != nil {
		t.Fatal(err)
	}

	record := "/api/v1/cluster/namespaces/a%2Fb"
	set, clear := d.seen[3], d.seen[4]
	if d.seen[0].Method != "GET" || d.seen[0].Path != record {
		t.Fatalf("read = %+v", d.seen[0])
	}

	want := map[string]any{"everyone": []any{"x"}, "by_grant": []any{}}
	if set.Method != "PUT" || set.Path != record+"/allowed-kinds" || set.Token != "cluster" || !reflect.DeepEqual(set.Body, want) {
		t.Fatalf("set = %+v", set)
	}

	if clear.Method != "DELETE" || clear.Path != record+"/allowed-kinds" || clear.Token != "cluster" || clear.Body != nil {
		t.Fatalf("clear = %+v", clear)
	}

	d.answer(http.StatusForbidden, `{"error":"only a tenant administrator or the operator may set allowed kinds"}`)
	if err := c.ClearAllowedKinds(ctx, "a/b"); !IsRefused(err) || IsKindNotAllowed(err) {
		t.Fatalf("refusal = %v", err)
	}
}

func TestGrantNamespaceKinds(t *testing.T) {
	d := &recordingDirectory{}
	srv := httptest.NewServer(d)
	defer srv.Close()
	c := New(srv.URL, "", nil)
	c.Bearer = "tok"
	ctx := context.Background()

	list, empty := []string{"post.ask_merge"}, []string{}
	for _, err := range []error{
		c.GrantNamespace(ctx, "bob", "ns", "write"),
		c.GrantNamespaceWith(ctx, "bob", "ns", "write", nil),
		c.GrantNamespaceWith(ctx, "bob", "ns", "write", &list),
		c.GrantNamespaceWith(ctx, "bob", "ns", "write", &empty),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	for i, kinds := range []any{nil, nil, []any{"post.ask_merge"}, []any{}} {
		want := map[string]any{"username": "bob", "namespace": "ns", "access": "write"}
		if kinds != nil {
			want["kinds"] = kinds
		}

		got := d.seen[i]
		if got.Method != "POST" || got.Path != "/api/v1/tenant/grants" || !reflect.DeepEqual(got.Body, want) {
			t.Fatalf("grant %d = %+v, want body %v", i, got, want)
		}
	}
}

func TestAppendKindRefusal(t *testing.T) {
	// The member's shape (writeKindRefusal): keys sorted, so a long message
	// stands before row. The message here is past the 256 bytes that the
	// error text keeps.
	long := strings.Repeat("x", 300)
	cases := []struct {
		name, body string
		status     int
		want       *KindNotAllowedError
	}{
		{"a refused kind", `{"code":"kind_not_allowed","error":"` + long + `","kind":"post.decision","row":2}`, 403,
			&KindNotAllowedError{Row: 2, Kind: "post.decision"}},
		{"a row with no kind", `{"code":"kind_not_allowed","error":"no","kind":"","row":0}`, 403, &KindNotAllowedError{}},
		{"another 403", `{"error":"forbidden"}`, 403, nil},
		{"the code with another status", `{"code":"kind_not_allowed","row":1}`, 400, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer member.Close()

			app := &Appender{c: New("", "", nil), namespace: "ns", url: member.URL}
			_, err := app.Append(context.Background(), []types.Record{{"kind": "post.decision"}})
			if err == nil || !strings.Contains(err.Error(), "append ns: HTTP "+itoa(int64(tc.status))) {
				t.Fatalf("err = %v", err)
			}

			var got *KindNotAllowedError
			if found := errors.As(err, &got); found != (tc.want != nil) || found != IsKindNotAllowed(err) {
				t.Fatalf("typed = %v, err = %v", found, err)
			}

			if tc.want != nil && (got.Row != tc.want.Row || got.Kind != tc.want.Kind || !IsRefused(err)) {
				t.Fatalf("got row %d kind %q", got.Row, got.Kind)
			}
		})
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// A nil list is refused before the request: the directory would refuse
// it too, and an omitted list is more likely a mistake than a wish.
func TestSetAllowedKindsRefusesANilList(t *testing.T) {
	d := &recordingDirectory{}
	srv := httptest.NewServer(d)
	defer srv.Close()
	c := New(srv.URL, "cluster", nil)

	for _, rules := range []AllowedKinds{{}, {Everyone: []string{"x"}}, {ByGrant: []string{"x"}}} {
		if err := c.SetAllowedKinds(context.Background(), "ns", rules); !errors.Is(err, ErrKindListMissing) {
			t.Fatalf("%+v: err = %v", rules, err)
		}
	}

	if len(d.seen) != 0 {
		t.Fatalf("sent %d requests", len(d.seen))
	}
}

// A pointer to a nil slice says "set the kinds", so it goes out as [],
// never as null: the directory reads null as no field, which keeps them.
func TestAPointerToANilSliceSendsAnEmptyList(t *testing.T) {
	d := &recordingDirectory{}
	srv := httptest.NewServer(d)
	defer srv.Close()
	c := New(srv.URL, "", nil)
	c.Bearer = "tok"
	ctx := context.Background()

	var none []string
	if err := c.GrantNamespaceWith(ctx, "bob", "ns", "write", &none); err != nil {
		t.Fatal(err)
	}

	if err := c.SetTeamGrant(ctx, "t", "ns", "write", &none); err != nil {
		t.Fatal(err)
	}

	if len(d.seen) != 2 {
		t.Fatalf("sent %d requests, want 2", len(d.seen))
	}

	for i, got := range d.seen {
		if kinds, ok := got.Body["kinds"]; !ok || !reflect.DeepEqual(kinds, []any{}) {
			t.Fatalf("request %d body = %v, want kinds []", i, got.Body)
		}
	}
}

// After a kind refusal the write ticket is gone, from the map and the
// disk, so the next call carries the rules as they are now. The read
// ticket has no kinds and stays.
func TestAKindRefusalDropsTheWriteTicket(t *testing.T) {
	c, mints := kindsDirectory(t, `,"kinds":["post.comment"]`)
	c.Cache = NewDiskCache(t.TempDir(), "me")
	read := cachedTicket{raw: "r", exp: time.Now().Add(time.Hour), kindsKnown: true}
	c.rememberTicket("ns|read", read)

	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"kind_not_allowed","error":"record 0: no","kind":"post.decision","row":0}`))
	}))
	defer member.Close()

	app := &Appender{c: c, namespace: "ns", url: member.URL}
	if _, err := app.Append(context.Background(), []types.Record{{"kind": "post.decision"}}); !IsKindNotAllowed(err) {
		t.Fatalf("err = %v", err)
	}

	if mints.Load() != 1 {
		t.Fatalf("mints = %d, want 1: the append is not sent again", mints.Load())
	}

	c.tickets.mu.Lock()
	_, inMap := c.tickets.byNS["ns|write"]
	kept := c.tickets.byNS["ns|read"]
	c.tickets.mu.Unlock()
	if _, onDisk := c.cachedTicket("ns", "write"); inMap || onDisk {
		t.Fatalf("write ticket kept: map %v, disk %v", inMap, onDisk)
	}

	if kept.raw != read.raw {
		t.Fatal("the read ticket was dropped too")
	}

	if _, _, err := c.WriteKinds(context.Background(), "ns"); err != nil || mints.Load() != 2 {
		t.Fatalf("WriteKinds after the refusal: %v, mints %d; want a new ticket", err, mints.Load())
	}
}

// Another refusal keeps the ticket: only a kind refusal says that its
// kinds can be old.
func TestAnotherForbiddenKeepsTheWriteTicket(t *testing.T) {
	c, mints := kindsDirectory(t, `,"kinds":["post.comment"]`)
	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"forbidden"}`))
	}))
	defer member.Close()

	app := &Appender{c: c, namespace: "ns", url: member.URL}
	if _, err := app.Append(context.Background(), []types.Record{{"kind": "post.comment"}}); err == nil || IsKindNotAllowed(err) {
		t.Fatalf("err = %v", err)
	}

	if _, _, err := c.WriteKinds(context.Background(), "ns"); err != nil || mints.Load() != 1 {
		t.Fatalf("WriteKinds: %v, mints %d; want the held ticket", err, mints.Load())
	}
}
