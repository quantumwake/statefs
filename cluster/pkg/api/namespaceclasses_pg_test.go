package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
)

// Namespace classes (the console's Shared / Private / Data / All groups)
// over the REAL store (TEST_PG_DSN; skips without it). The security
// oracle is the central rule for this feature: a class filter and
// a per-class count apply EXACTLY the narrowing the plain ?q= search
// applies — the tenant wall and the D-A10 viewer narrowing — so neither
// a page nor a number ever reveals a namespace the caller could not
// list. Each test seeds its own tenants from one run suffix.

// classRig is one API server over the real store, two tenants, and the
// seats the visibility cases need.
type classRig struct {
	t     *testing.T
	ts    *httptest.Server
	store *postgres.Store
	mint  *auth.JWT
	run   string
	group string

	a, b postgres.Tenant
	// Tenant A's seats: an admin, alice (no grants), bob (one grant on
	// the application's namespace), carol (owns the session records),
	// and an application seat that creates a namespace.
	admin, alice, bob, carol, app seat
	// Tenant B's admin.
	bAdmin seat
}

type seat struct {
	identityID, membershipID, username string
	tenant                             postgres.Tenant
	isAdmin                            bool
}

func newClassRig(t *testing.T) *classRig {
	t.Helper()
	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		t.Skip("TEST_PG_DSN not set")
	}

	ctx := context.Background()
	store, err := postgres.New(ctx, dsn, postgres.Options{})
	if err != nil || store.Ping(ctx) != nil {
		t.Fatal("TEST_PG_DSN is set, but the database does not answer") // a skip here let the package pass untested
	}

	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	r := &classRig{t: t, store: store, run: fmt.Sprintf("%d", time.Now().UnixNano())}
	r.group = "nsc-g-" + r.run
	if err := store.Register(ctx, cluster.Node{ID: r.group, BaseURL: "http://" + r.group}); err != nil {
		t.Fatal(err)
	}

	r.a = r.tenant("nsc-a")
	r.b = r.tenant("nsc-b")
	r.admin = r.seat(r.a, "admin", true)
	r.alice = r.seat(r.a, "alice", false)
	r.bob = r.seat(r.a, "bob", false)
	r.carol = r.seat(r.a, "carol", false)
	r.app = r.seat(r.a, "app", false)
	r.bAdmin = r.seat(r.b, "badmin", true)

	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	// The router resolves through the in-memory registry, so the store's
	// group is registered there too: a create of an existing name answers
	// with the namespace's placement, read through the router.
	if err := reg.Register(ctx, cluster.Node{ID: r.group, BaseURL: "http://" + r.group}); err != nil {
		t.Fatal(err)
	}

	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.Read = clustercredStatic("op-token")
	srv.WithScopes(store)
	srv.WithTrash(store)
	r.mint = auth.NewJWT([]byte("nsc-secret"), nil)
	srv.WithAuth(auth.Chain{r.mint}, r.mint, 0)
	srv.WithScopeAuthorizer(api.ClaimsAuthorizer{Srv: srv})
	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}

	srv.WithIdentity(store, signer, 0)
	r.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(r.ts.Close)
	return r
}

func (r *classRig) tenant(prefix string) postgres.Tenant {
	r.t.Helper()
	tn, err := r.store.CreateTenant(context.Background(), prefix+"-"+r.run, prefix, nil)
	if err != nil {
		r.t.Fatal(err)
	}

	return tn
}

func (r *classRig) seat(tn postgres.Tenant, name string, admin bool) seat {
	r.t.Helper()
	ctx := context.Background()
	ident, err := r.store.CreateIdentity(ctx, name+"-"+tn.Slug, "person", nil)
	if err != nil {
		r.t.Fatal(err)
	}

	m, err := r.store.AddMembership(ctx, ident.ID, tn.ID, admin, nil)
	if err != nil {
		r.t.Fatal(err)
	}

	return seat{identityID: ident.ID, membershipID: m.ID, username: ident.Username, tenant: tn, isAdmin: admin}
}

// token mints the seat's acting token, read capability only — the
// capability the console's search runs on.
func (r *classRig) token(s seat) string {
	r.t.Helper()
	id := auth.Identity{
		Username: s.username, IdentityID: s.identityID, Kind: "person",
		TenantSlug: s.tenant.Slug, TenantID: s.tenant.ID, MembershipID: s.membershipID,
		IsAdmin: s.isAdmin, Caps: []string{auth.CapRead},
	}
	tok, err := r.mint.Mint(id.Claims(), time.Hour)
	if err != nil {
		r.t.Fatal(err)
	}

	return tok
}

// pin creates one namespace in tn: scope carries the tenant (as every
// bearer-created scope does) plus the given classes (nil = no class key
// at all — a raw SDK write). owner and createdBy may be nil.
func (r *classRig) pin(tn postgres.Tenant, name string, classes []string, owner, createdBy *string) string {
	r.t.Helper()
	ctx := context.Background()
	ns := name + "-" + r.run
	if _, err := r.store.Pin(ctx, ns, r.group); err != nil {
		r.t.Fatal(err)
	}

	if ok, err := r.store.ClaimNamespace(ctx, ns, tn.ID, owner, createdBy); err != nil || !ok {
		r.t.Fatalf("claim %s: %v %v", ns, ok, err)
	}

	scope := map[string]any{"tenant": tn.Slug}
	if classes != nil {
		scope["class"] = classes
	}

	if err := r.store.SetScope(ctx, ns, scope, false); err != nil {
		r.t.Fatal(err)
	}

	if err := r.store.SetNamespaceDisplayName(ctx, ns, ns); err != nil {
		r.t.Fatal(err)
	}

	return ns
}

// listing is one ?q= answer: the page, and when counts=true, the
// per-group numbers.
type listing struct {
	Count      int                            `json:"count"`
	Total      *int                           `json:"total"`
	Namespaces []postgres.NamespaceMeta       `json:"namespaces"`
	Counts     *postgres.NamespaceClassCounts `json:"counts"`
}

func (r *classRig) list(tok string, params url.Values) listing {
	r.t.Helper()
	if !params.Has("q") {
		params.Set("q", "")
	}

	params.Set("limit", "1000")
	resp := call(r.t, r.ts, http.MethodGet, "/api/v1/cluster/namespaces?"+params.Encode(), tok, "")
	if resp.StatusCode != http.StatusOK {
		r.t.Fatalf("GET ?%s: %d", params.Encode(), resp.StatusCode)
	}

	var out listing
	decode(r.t, resp, &out)
	return out
}

func names(metas []postgres.NamespaceMeta) []string {
	out := make([]string, 0, len(metas))
	for _, m := range metas {
		out = append(out, m.Namespace)
	}

	sort.Strings(out)
	return out
}

func sorted(in ...string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

func sameNames(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}

func classCount(c *postgres.NamespaceClassCounts, class string) (int, bool) {
	for _, cc := range c.Classes {
		if cc.Class == class {
			return cc.Count, true
		}
	}

	return 0, false
}

// classWorld is the visibility fixture: three channels (operator-made,
// tenant-wide), carol's session records and her one secret-class
// namespace (owned, so only carol and the admin may list them), an
// application-created shared namespace (grant-gated: bob holds the
// grant, alice does not), two raw data namespaces, a trashed shared
// namespace, and tenant B's shared channel.
type classWorld struct {
	channels, sessions, raw []string
	secret, appNS, trashed  string
	bChannel                string
}

func seedClassWorld(r *classRig) classWorld {
	r.t.Helper()
	ctx := context.Background()
	var w classWorld
	for i := 1; i <= 3; i++ {
		w.channels = append(w.channels, r.pin(r.a, fmt.Sprintf("nsc-ch%d", i), []string{"shared"}, nil, nil))
	}

	carol := r.carol.membershipID
	for i := 1; i <= 4; i++ {
		w.sessions = append(w.sessions, r.pin(r.a, fmt.Sprintf("nsc-sess%d", i), []string{"private", "session"}, &carol, nil))
	}

	w.secret = r.pin(r.a, "nsc-secret", []string{"secret-project"}, &carol, nil)
	appSeat := r.app.membershipID
	w.appNS = r.pin(r.a, "nsc-appns", []string{"shared"}, nil, &appSeat)
	if err := r.store.UpsertGrant(ctx, r.bob.membershipID, w.appNS, "read", nil); err != nil {
		r.t.Fatal(err)
	}

	w.raw = append(w.raw, r.pin(r.a, "nsc-raw1", nil, nil, nil), r.pin(r.a, "nsc-raw2", nil, nil, nil))
	w.trashed = r.pin(r.a, "nsc-trashed", []string{"shared"}, nil, nil)
	if _, err := r.store.TrashNamespace(ctx, w.trashed, nil); err != nil {
		r.t.Fatal(err)
	}

	w.bChannel = r.pin(r.b, "nsc-bch", []string{"shared", "b-only"}, nil, nil)
	return w
}

// TestNamespaceClassesVisibility is the central invariant, tested first:
// every class page and every count is the caller's ?q= view, never more.
func TestNamespaceClassesVisibility(t *testing.T) {
	r := newClassRig(t)
	w := seedClassWorld(r)

	type want struct {
		all, unclassified int
		classes           map[string]int // exactly these classes, with these counts
		shared            []string
	}

	cases := []struct {
		name string
		seat seat
		want want
	}{
		{
			// No grants: the three channels and the two raw namespaces —
			// the operator-made, tenant-wide pins. Carol's records, her
			// secret class, the application's namespace, the trash and
			// tenant B are all absent, from the page AND the numbers.
			name: "alice (no grants)", seat: r.alice,
			want: want{all: 5, unclassified: 2, classes: map[string]int{"shared": 3}, shared: w.channels},
		},
		{
			// One grant: the application's namespace joins Shared, nothing else.
			name: "bob (grant on the application's namespace)", seat: r.bob,
			want: want{all: 6, unclassified: 2, classes: map[string]int{"shared": 4}, shared: append(append([]string{}, w.channels...), w.appNS)},
		},
		{
			name: "carol (owns the session records)", seat: r.carol,
			want: want{all: 10, unclassified: 2,
				classes: map[string]int{"shared": 3, "private": 4, "session": 4, "secret-project": 1}, shared: w.channels},
		},
		{
			// The admin keeps the whole tenant wall — but only tenant A's,
			// and never the trash.
			name: "tenant A admin", seat: r.admin,
			want: want{all: 11, unclassified: 2,
				classes: map[string]int{"shared": 4, "private": 4, "session": 4, "secret-project": 1},
				shared:  append(append([]string{}, w.channels...), w.appNS)},
		},
		{
			name: "tenant B admin", seat: r.bAdmin,
			want: want{all: 1, unclassified: 0, classes: map[string]int{"shared": 1, "b-only": 1}, shared: []string{w.bChannel}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok := r.token(tc.seat)
			out := r.list(tok, url.Values{"counts": {"true"}})
			if out.Counts == nil {
				t.Fatal("counts=true answered no counts")
			}

			c := out.Counts
			if c.All != tc.want.all || c.Unclassified != tc.want.unclassified {
				t.Fatalf("counts all=%d unclassified=%d, want %d/%d (%+v)", c.All, c.Unclassified, tc.want.all, tc.want.unclassified, c)
			}

			if len(c.Classes) != len(tc.want.classes) {
				t.Fatalf("classes %+v, want exactly %v — a class name the caller cannot list must not appear", c.Classes, tc.want.classes)
			}

			for class, n := range tc.want.classes {
				if got, ok := classCount(c, class); !ok || got != n {
					t.Fatalf("class %q count %d (present %v), want %d", class, got, ok, n)
				}
			}

			shared := r.list(tok, url.Values{"class": {"shared"}})
			if !sameNames(names(shared.Namespaces), sorted(tc.want.shared...)) {
				t.Fatalf("class=shared listed %v, want %v", names(shared.Namespaces), sorted(tc.want.shared...))
			}

			// The plain ?q= page is the ground truth: All must be it, and
			// every count must equal the size of its own class page.
			plain := r.list(tok, url.Values{})
			if len(plain.Namespaces) != c.All {
				t.Fatalf("plain ?q= lists %d, counts.all says %d", len(plain.Namespaces), c.All)
			}

			visible := map[string]bool{}
			for _, m := range plain.Namespaces {
				visible[m.Namespace] = true
			}

			for _, cc := range c.Classes {
				page := r.list(tok, url.Values{"class": {cc.Class}, "counts": {"true"}})
				if len(page.Namespaces) != cc.Count || page.Total == nil || *page.Total != cc.Count {
					t.Fatalf("class %q: page %d, total %v, count %d — the number and the page disagree", cc.Class, len(page.Namespaces), page.Total, cc.Count)
				}

				for _, m := range page.Namespaces {
					if !visible[m.Namespace] {
						t.Fatalf("class %q listed %s, which the plain ?q= search hides", cc.Class, m.Namespace)
					}
				}
			}

			data := r.list(tok, url.Values{"unclassified": {"true"}})
			if len(data.Namespaces) != c.Unclassified {
				t.Fatalf("unclassified page %d, count %d", len(data.Namespaces), c.Unclassified)
			}

			for _, m := range data.Namespaces {
				if _, has := m.Scope["class"]; has || !visible[m.Namespace] {
					t.Fatalf("unclassified listed %s (scope %v)", m.Namespace, m.Scope)
				}
			}

			// Every namespace any group lists must also open on the
			// single-record route: the groups never show what the
			// record route (and so the ticket rule) would refuse.
			for ns := range visible {
				resp := call(t, r.ts, http.MethodGet, "/api/v1/cluster/namespaces/"+ns, tok, "")
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("listed %s but its record answers %d", ns, resp.StatusCode)
				}
			}
		})
	}

	// The private group answers alice an empty page and a zero total —
	// never carol's four records.
	priv := r.list(r.token(r.alice), url.Values{"class": {"private"}, "counts": {"true"}})
	if len(priv.Namespaces) != 0 || priv.Total == nil || *priv.Total != 0 {
		t.Fatalf("alice's private group: %v, total %v", names(priv.Namespaces), priv.Total)
	}

	// Naming tenant B's class from tenant A reveals nothing either.
	bOnly := r.list(r.token(r.admin), url.Values{"class": {"b-only"}, "counts": {"true"}})
	if len(bOnly.Namespaces) != 0 || *bOnly.Total != 0 {
		t.Fatalf("tenant A admin, class=b-only: %v", names(bOnly.Namespaces))
	}
}

// TestNamespaceClassesComposeWithSearchAndPaging: the class filter, the
// name search and limit/offset are one query, so they compose, and the
// counts follow the name search.
func TestNamespaceClassesComposeWithSearchAndPaging(t *testing.T) {
	r := newClassRig(t)
	w := seedClassWorld(r)
	tok := r.token(r.carol)

	// "sess" narrows to the session records; the counts follow.
	out := r.list(tok, url.Values{"q": {"sess"}, "counts": {"true"}})
	if out.Counts.All != 4 || out.Counts.Unclassified != 0 {
		t.Fatalf("q=sess counts: %+v", out.Counts)
	}

	if n, _ := classCount(out.Counts, "shared"); n != 0 {
		t.Fatalf("q=sess still counts shared: %+v", out.Counts)
	}

	// Paging walks the class page without overlap.
	seen := map[string]bool{}
	for offset := 0; offset < 4; offset += 2 {
		resp := call(t, r.ts, http.MethodGet, fmt.Sprintf("/api/v1/cluster/namespaces?q=&class=private&limit=2&offset=%d&counts=true", offset), tok, "")
		var page listing
		decode(t, resp, &page)
		if len(page.Namespaces) != 2 || page.Total == nil || *page.Total != 4 {
			t.Fatalf("offset %d: %v total %v", offset, names(page.Namespaces), page.Total)
		}

		for _, m := range page.Namespaces {
			if seen[m.Namespace] {
				t.Fatalf("offset %d repeated %s", offset, m.Namespace)
			}

			seen[m.Namespace] = true
		}
	}

	if !sameNames(sortedKeys(seen), sorted(w.sessions...)) {
		t.Fatalf("paged private group %v, want %v", sortedKeys(seen), sorted(w.sessions...))
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	sort.Strings(out)
	return out
}

// TestNamespaceClassesAdditive: a ?q= request without the new parameters
// answers exactly the keys it always did; the scope search refuses the
// new parameters rather than silently ignoring a filter; and the two
// class filters cannot be combined.
func TestNamespaceClassesAdditive(t *testing.T) {
	r := newClassRig(t)
	seedClassWorld(r)
	tok := r.token(r.alice)

	got, out := doJSON(t, r.ts, http.MethodGet, "/api/v1/cluster/namespaces?q=", tok, "")
	if got != http.StatusOK {
		t.Fatalf("?q=: %d", got)
	}

	keys := sortedKeys(map[string]bool{})
	for k := range out {
		keys = append(keys, k)
	}

	sort.Strings(keys)
	if !sameNames(keys, sorted("count", "namespaces", "owner", "limit", "offset", "page_cap")) {
		t.Fatalf("?q= without class params answered keys %v", keys)
	}

	for _, path := range []string{
		"/api/v1/cluster/namespaces?class=shared",
		"/api/v1/cluster/namespaces?scope=%7B%7D&counts=true",
		"/api/v1/cluster/namespaces?q=&class=shared&unclassified=true",
		"/api/v1/cluster/namespaces?q=&unclassified=maybe",
		"/api/v1/cluster/namespaces?q=&counts=maybe",
		"/api/v1/cluster/namespaces?q=&tags=maybe",
		"/api/v1/cluster/namespaces?scope=%7B%7D&tags=true",
	} {
		if got, body := doJSON(t, r.ts, http.MethodGet, path, tok, ""); got != http.StatusBadRequest {
			t.Fatalf("GET %s: %d %v, want 400", path, got, body)
		}
	}

	// No bearer at all is refused before any count is taken.
	if got, _ := doJSON(t, r.ts, http.MethodGet, "/api/v1/cluster/namespaces?q=&counts=true", "", ""); got != http.StatusUnauthorized {
		t.Fatalf("anonymous counts: %d, want 401", got)
	}
}

// TestNamespaceTagSearch: tags=true makes q match a part of a tag too, for
// the page and the counts, and it shows nobody a namespace that the plain
// search hides from them. Without the parameter, tags match nothing.
func TestNamespaceTagSearch(t *testing.T) {
	r := newClassRig(t)
	w := seedClassWorld(r)
	for _, ns := range []string{w.channels[0], w.secret, w.trashed} {
		if err := r.store.SetScope(context.Background(), ns, map[string]any{"tags": []string{"Finance", "daily"}}, true); err != nil {
			t.Fatal(err)
		}
	}

	search := func(s seat, params url.Values) listing {
		params.Set("q", "financ")
		params.Set("counts", "true")
		return r.list(r.token(s), params)
	}

	if out := search(r.admin, url.Values{}); len(out.Namespaces) != 0 || out.Counts.All != 0 {
		t.Fatalf("no tags parameter: %v, counts %+v", names(out.Namespaces), out.Counts)
	}

	for _, tc := range []struct {
		who  seat
		want []string
	}{
		{r.admin, sorted(w.channels[0], w.secret)},
		{r.carol, sorted(w.channels[0], w.secret)},
		{r.alice, sorted(w.channels[0])}, // not carol's
		{r.bAdmin, nil},                  // not tenant A's
	} {
		out := search(tc.who, url.Values{"tags": {"true"}})
		if got := names(out.Namespaces); !sameNames(got, tc.want) {
			t.Fatalf("%s: %v, want %v", tc.who.username, got, tc.want)
		}

		if out.Counts.All != len(tc.want) || *out.Total != len(tc.want) {
			t.Fatalf("%s: counts %+v, total %d, want %d", tc.who.username, out.Counts, *out.Total, len(tc.want))
		}
	}

	// It composes with the class filter: one WHERE.
	out := search(r.carol, url.Values{"tags": {"true"}, "class": {"shared"}})
	if got := names(out.Namespaces); !sameNames(got, []string{w.channels[0]}) {
		t.Fatalf("shared only: %v", got)
	}
}
