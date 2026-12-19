package api_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/assertion"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// The allowed kinds (RFC-0035), through the real mux. The world is
// trash_test.go's: alice is the admin, bob owns the namespace, dave gets
// grants, carol is a plain member, and mallory administers another tenant.

const kindRules = `{"everyone":["post.comment","post.claim"],"by_grant":["post.ask_merge","post.decision"]}`

// everyoneKinds is the part of kindRules that each writer gets.
var everyoneKinds = []string{"post.comment", "post.claim"}

func kindsPath(ns string) string { return "/api/v1/cluster/namespaces/" + ns + "/allowed-kinds" }

// newKindsWorld is a trash world with one namespace of bob, "chat".
func newKindsWorld(t *testing.T) *trashWorld {
	t.Helper()
	w := newTrashWorld(t)
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces", w.owner, `{"namespace":"chat","display_name":"chat"}`), http.StatusOK, "create chat")
	return w
}

func (w *trashWorld) setRules(t *testing.T, ns, body string) {
	t.Helper()
	wantStatus(t, call(t, w.ts, http.MethodPut, kindsPath(ns), w.admin, body), http.StatusOK, "set rules on "+ns)
}

func (w *trashWorld) grant(t *testing.T, tok, body string) {
	t.Helper()
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/tenant/grants", tok, body), http.StatusOK, "grant "+body)
}

func (w *trashWorld) seatID(t *testing.T, username string) string {
	t.Helper()
	for id, seat := range w.ids.memberships {
		if seat.Username == username {
			return id
		}
	}

	t.Fatalf("no seat for %s", username)
	return ""
}

// grantOf answers what the grants list shows for one grant.
func (w *trashWorld) grantOf(t *testing.T, username string) (access string, kinds []string) {
	t.Helper()
	var out struct {
		Grants []struct {
			Access string   `json:"access"`
			Kinds  []string `json:"kinds"`
		} `json:"grants"`
	}
	decode(t, call(t, w.ts, http.MethodGet, "/api/v1/tenant/grants?namespace=chat&username="+username, w.admin, ""), &out)
	if len(out.Grants) != 1 {
		t.Fatalf("%s has %d grants on chat, want 1", username, len(out.Grants))
	}

	return out.Grants[0].Access, out.Grants[0].Kinds
}

// mintKinds mints a ticket and answers the kinds of the signed payload. It
// also proves that the answer and the ticket agree, and that the answer
// has the kinds field only when the ticket has it.
func mintKinds(t *testing.T, ts *httptest.Server, tok, ns, verbs string) (ticket.Payload, []string) {
	t.Helper()
	resp := call(t, ts, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs="+verbs, tok, "")
	wantStatus(t, resp, http.StatusOK, verbs+" ticket on "+ns)
	var answer map[string]json.RawMessage
	decode(t, resp, &answer)

	var raw string
	if err := json.Unmarshal(answer["ticket"], &raw); err != nil {
		t.Fatal(err)
	}

	var key struct {
		PublicKey string `json:"public_key"`
	}
	decode(t, call(t, ts, http.MethodGet, "/auth/ticket/pubkey", "", ""), &key)
	pub, err := base64.StdEncoding.DecodeString(key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	payload, err := ticket.Verify(pub, raw, time.Now(), 0)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}

	field, there := answer["kinds"]
	if there != (payload.Kinds != nil) {
		t.Fatalf("answer has kinds = %v, ticket kinds = %#v", there, payload.Kinds)
	}

	if !there {
		return payload, nil
	}

	var shown []string
	if err := json.Unmarshal(field, &shown); err != nil || !slices.Equal(shown, payload.Kinds) {
		t.Fatalf("answer kinds = %s, ticket kinds = %q", field, payload.Kinds)
	}

	return payload, payload.Kinds
}

func wantKinds(t *testing.T, got, want []string, who string) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: no kinds field, so no limit; want %q", who, want)
	}

	if !slices.Equal(got, want) {
		t.Fatalf("%s: kinds = %q, want %q", who, got, want)
	}
}

// A namespace with no rules is as before: no field in the ticket or in the
// answer, for each caller. The kinds of a grant do nothing there.
func TestTicketHasNoKindsWithoutRules(t *testing.T) {
	w := newKindsWorld(t)
	w.grant(t, w.admin, `{"username":"dave","namespace":"chat","access":"write","kinds":["post.decision"]}`)
	for who, tok := range map[string]string{"owner": w.owner, "admin": w.admin, "grantee": w.grantee} {
		if _, kinds := mintKinds(t, w.ts, tok, "chat", "read,write"); kinds != nil {
			t.Errorf("%s: kinds = %q on a namespace with no rules", who, kinds)
		}
	}

	var record map[string]any
	decode(t, call(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces/chat", w.owner, ""), &record)
	if rules, there := record["allowed_kinds"]; there {
		t.Errorf("the record has allowed_kinds = %v, want no field", rules)
	}
}

// The join of RFC-0035 §4.2, and who gets a by_grant kind: only an account
// with a write grant that names it. Owners and administrators too.
func TestTicketKindsJoinTheRulesAndTheGrant(t *testing.T) {
	w := newKindsWorld(t)
	w.setRules(t, "chat", kindRules)
	w.grant(t, w.admin, `{"username":"dave","namespace":"chat","access":"write"}`)

	for who, tok := range map[string]string{"owner": w.owner, "admin": w.admin, "grantee": w.grantee} {
		_, kinds := mintKinds(t, w.ts, tok, "chat", "read,write")
		wantKinds(t, kinds, everyoneKinds, who+" with no by_grant kind")
		// A ticket that only reads needs no kinds.
		if _, kinds := mintKinds(t, w.ts, tok, "chat", "read"); kinds != nil {
			t.Errorf("%s: a read ticket has kinds %q", who, kinds)
		}
	}

	// An administrator can give the kind to each of them, also to itself.
	for username, tok := range map[string]string{"bob": w.owner, "alice": w.admin, "dave": w.grantee} {
		w.grant(t, w.admin, `{"username":"`+username+`","namespace":"chat","access":"write","kinds":["post.ask_merge"]}`)
		_, kinds := mintKinds(t, w.ts, tok, "chat", "write")
		wantKinds(t, kinds, append(slices.Clone(everyoneKinds), "post.ask_merge"), username+" with a grant")
	}
}

// A kind in a grant that is not in by_grant is stored, but it does not get
// into the ticket. It starts to work when an administrator adds it there.
func TestGrantCannotGiveMoreThanTheNamespace(t *testing.T) {
	w := newKindsWorld(t)
	w.setRules(t, "chat", kindRules)
	w.grant(t, w.admin, `{"username":"dave","namespace":"chat","access":"write","kinds":["post.ask_delete","Post.Decision"]}`)
	_, kinds := mintKinds(t, w.ts, w.grantee, "chat", "write")
	wantKinds(t, kinds, everyoneKinds, "a grant with kinds that are not in by_grant")
	if _, stored := w.grantOf(t, "dave"); !slices.Equal(stored, []string{"post.ask_delete", "Post.Decision"}) {
		t.Fatalf("stored kinds = %q", stored)
	}

	w.setRules(t, "chat", `{"everyone":[],"by_grant":["post.ask_delete"]}`)
	_, kinds = mintKinds(t, w.ts, w.grantee, "chat", "write")
	wantKinds(t, kinds, []string{"post.ask_delete"}, "after the rules name the kind")
}

// Two empty lists refuse all rows. The ticket must say so with an empty
// list, because no list means no limit.
func TestEmptyRulesGiveAnEmptyList(t *testing.T) {
	w := newKindsWorld(t)
	w.setRules(t, "chat", `{"everyone":[],"by_grant":[]}`)
	_, kinds := mintKinds(t, w.ts, w.owner, "chat", "write")
	wantKinds(t, kinds, []string{}, "owner")
}

// A read grant has no kinds: a request with both is refused, and an owner
// who can write without the grant gets no kind from one.
func TestReadGrantGivesNoKinds(t *testing.T) {
	w := newKindsWorld(t)
	w.setRules(t, "chat", kindRules)
	resp := call(t, w.ts, http.MethodPost, "/api/v1/tenant/grants", w.admin, `{"username":"bob","namespace":"chat","access":"read","kinds":["post.decision"]}`)
	wantStatus(t, resp, http.StatusBadRequest, "read with kinds")
	w.grant(t, w.admin, `{"username":"bob","namespace":"chat","access":"read","kinds":[]}`)
	_, kinds := mintKinds(t, w.ts, w.owner, "chat", "write")
	wantKinds(t, kinds, everyoneKinds, "owner with a read grant")
}

// An owner shares read and write, but never kinds: not in a request with
// kinds, and not as a side effect of one without.
func TestOwnerCannotSetKinds(t *testing.T) {
	w := newKindsWorld(t)
	w.setRules(t, "chat", kindRules)
	const daveWrites = `{"username":"dave","namespace":"chat","access":"write"`

	for name, body := range map[string]string{
		"a kind for another account": daveWrites + `,"kinds":["post.decision"]}`,
		"an empty list":              daveWrites + `,"kinds":[]}`,
		"a kind for itself":          `{"username":"bob","namespace":"chat","access":"write","kinds":["post.decision"]}`,
	} {
		wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/tenant/grants", w.owner, body), http.StatusForbidden, name)
	}

	// A new grant from the owner has no kinds.
	w.grant(t, w.owner, daveWrites+`}`)
	if _, kinds := w.grantOf(t, "dave"); len(kinds) != 0 {
		t.Fatalf("an owner's grant has kinds %q", kinds)
	}

	// The owner sets write again, and the kinds stay: not more, not less.
	w.grant(t, w.admin, daveWrites+`,"kinds":["post.ask_merge"]}`)
	w.grant(t, w.owner, daveWrites+`}`)
	_, kinds := mintKinds(t, w.ts, w.grantee, "chat", "write")
	wantKinds(t, kinds, append(slices.Clone(everyoneKinds), "post.ask_merge"), "dave")

	// An administrator takes write away. The owner gives write again, and
	// that must not bring the kind back.
	w.grant(t, w.admin, `{"username":"dave","namespace":"chat","access":"read"}`)
	w.grant(t, w.owner, daveWrites+`}`)
	if access, kinds := w.grantOf(t, "dave"); access != "write" || len(kinds) != 0 {
		t.Fatalf("the owner brought a kind back: access %s, kinds %q", access, kinds)
	}

	// The owner removes the grant and makes it again: the kinds are gone.
	wantStatus(t, call(t, w.ts, http.MethodDelete, "/api/v1/tenant/grants?username=dave&namespace=chat", w.owner, ""), http.StatusOK, "revoke")
	w.grant(t, w.owner, daveWrites+`}`)
	if _, kinds := w.grantOf(t, "dave"); len(kinds) != 0 {
		t.Fatalf("a new grant got the kinds of the old one: %q", kinds)
	}
}

// An administrator's request: no field keeps the kinds, [] removes them.
// The answer repeats the kinds only when the request set them.
func TestAdminSetsAndClearsTheKindsOfAGrant(t *testing.T) {
	w := newKindsWorld(t)
	steps := []struct {
		field, answer string
		want          []string
	}{
		{`,"kinds":["post.ask_merge"]`, `"kinds":["post.ask_merge"]`, []string{"post.ask_merge"}},
		{``, ``, []string{"post.ask_merge"}},
		{`,"kinds":null`, ``, []string{"post.ask_merge"}},
		{`,"kinds":[]`, `"kinds":[]`, []string{}},
	}

	for _, step := range steps {
		resp := call(t, w.ts, http.MethodPost, "/api/v1/tenant/grants", w.admin, `{"username":"dave","namespace":"chat","access":"write"`+step.field+`}`)
		body := bodyOf(t, resp)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, step.answer) || (step.answer == "" && strings.Contains(body, "kinds")) {
			t.Fatalf("step %q: %d %s", step.field, resp.StatusCode, body)
		}

		if _, kinds := w.grantOf(t, "dave"); kinds == nil || !slices.Equal(kinds, step.want) {
			t.Fatalf("step %q: kinds = %#v, want %q", step.field, kinds, step.want)
		}
	}
}

func TestKindValidation(t *testing.T) {
	w := newKindsWorld(t)
	many := func(n int) string {
		kinds := make([]string, n)
		for i := range kinds {
			kinds[i] = fmt.Sprintf("post.%0*d", 59, i) // 64 bytes each
		}

		b, _ := json.Marshal(kinds)
		return string(b)
	}

	rules := []struct {
		name, body string
		want       int
	}{
		{"the maximum", `{"everyone":` + many(32) + `,"by_grant":[]}`, http.StatusOK},
		{"33 kinds", `{"everyone":` + many(32) + `,"by_grant":["x"]}`, http.StatusBadRequest},
		{"65 bytes", `{"everyone":["` + strings.Repeat("k", 65) + `"],"by_grant":[]}`, http.StatusBadRequest},
		{"an empty kind", `{"everyone":[""],"by_grant":[]}`, http.StatusBadRequest},
		{"two times", `{"everyone":["a","a"],"by_grant":[]}`, http.StatusBadRequest},
		{"in the two lists", `{"everyone":["a"],"by_grant":["a"]}`, http.StatusBadRequest},
		{"a space", `{"everyone":["a b"],"by_grant":[]}`, http.StatusBadRequest},
		{"no by_grant", `{"everyone":["a"]}`, http.StatusBadRequest},
		{"no lists", `{}`, http.StatusBadRequest},
		{"null", `{"everyone":null,"by_grant":[]}`, http.StatusBadRequest},
		{"not a list", `{"everyone":"a","by_grant":[]}`, http.StatusBadRequest},
		{"not JSON", `x`, http.StatusBadRequest},
	}
	for _, tc := range rules {
		wantStatus(t, call(t, w.ts, http.MethodPut, kindsPath("chat"), w.admin, tc.body), tc.want, "rules: "+tc.name)
	}

	// Only the first request was stored.
	if got := w.ids.scopes.rulesOf("chat"); got == nil || len(got.Everyone) != 32 {
		t.Fatalf("stored rules = %+v", got)
	}

	grants := []struct {
		name, kinds string
		want        int
	}{
		{"the maximum", many(32), http.StatusOK},
		{"33 kinds", many(33), http.StatusBadRequest},
		{"two times", `["a","a"]`, http.StatusBadRequest},
		{"a bad character", `["a\n"]`, http.StatusBadRequest},
		{"not a list", `"a"`, http.StatusBadRequest},
	}
	for _, tc := range grants {
		wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/tenant/grants", w.admin,
			`{"username":"dave","namespace":"chat","access":"write","kinds":`+tc.kinds+`}`), tc.want, "grant: "+tc.name)
	}
}

// The exact answers of PUT and DELETE, and who can read the rules after.
func TestAllowedKindsRoutesAndReads(t *testing.T) {
	w := newKindsWorld(t)
	want := cluster.AllowedKinds{Everyone: everyoneKinds, ByGrant: []string{"post.ask_merge", "post.decision"}}
	type answer struct {
		Namespace    string                `json:"namespace"`
		AllowedKinds *cluster.AllowedKinds `json:"allowed_kinds"`
	}

	same := func(got *cluster.AllowedKinds, what string) {
		t.Helper()
		if got == nil || !slices.Equal(got.Everyone, want.Everyone) || !slices.Equal(got.ByGrant, want.ByGrant) {
			t.Fatalf("%s: rules = %+v, want %+v", what, got, want)
		}
	}

	resp := call(t, w.ts, http.MethodPut, kindsPath("chat"), w.admin, kindRules)
	wantStatus(t, resp, http.StatusOK, "admin PUT")
	var put answer
	decode(t, resp, &put)
	same(put.AllowedKinds, "PUT answer")

	// A member who can see the record can read the rules. An owner is one.
	w.grant(t, w.owner, `{"username":"dave","namespace":"chat","access":"read"}`)
	for who, tok := range map[string]string{"admin": w.admin, "owner": w.owner, "grantee": w.grantee} {
		var record answer
		decode(t, call(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces/chat", tok, ""), &record)
		same(record.AllowedKinds, who+" record")
	}

	for who, get := range map[string]func() *http.Response{
		"member search": func() *http.Response {
			return call(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces?q=chat", w.owner, "")
		},
		"operator search": func() *http.Response {
			return opCall(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces?tenant=acme&q=chat", "")
		},
	} {
		var found struct {
			Namespaces []answer `json:"namespaces"`
		}
		decode(t, get(), &found)
		if len(found.Namespaces) != 1 {
			t.Fatalf("%s: %d namespaces, want 1", who, len(found.Namespaces))
		}

		same(found.Namespaces[0].AllowedKinds, who)
	}

	// The operator removes the rules. A second DELETE is not an error.
	for range 2 {
		resp = opCall(t, w.ts, http.MethodDelete, kindsPath("chat"), "")
		if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK || strings.TrimSpace(body) != `{"allowed_kinds":null,"namespace":"chat"}` {
			t.Fatalf("operator DELETE: %d %s", resp.StatusCode, body)
		}
	}

	if _, kinds := mintKinds(t, w.ts, w.owner, "chat", "write"); kinds != nil {
		t.Fatalf("kinds = %q after the rules were removed", kinds)
	}
}

// Only an administrator of the tenant, or the operator, changes the rules.
// TestPermissionMatrix has the same rule for each credential; this test
// adds the answers and proves that a refusal stores nothing.
func TestOnlyAnAdminSetsTheRules(t *testing.T) {
	w := newKindsWorld(t)
	w.grant(t, w.admin, `{"username":"dave","namespace":"chat","access":"write"}`)
	for _, tc := range []struct {
		who, tok, ns string
		want         int
	}{
		{"owner", w.owner, "chat", http.StatusForbidden},
		{"grantee", w.grantee, "chat", http.StatusForbidden},
		{"member", w.peer, "chat", http.StatusForbidden},
		{"member, a name that does not exist", w.peer, "nope", http.StatusForbidden},
		{"admin of another tenant", w.alien, "chat", http.StatusNotFound},
		{"admin, a name that does not exist", w.admin, "nope", http.StatusNotFound},
		{"nobody", "", "chat", http.StatusUnauthorized},
	} {
		wantStatus(t, call(t, w.ts, http.MethodPut, kindsPath(tc.ns), tc.tok, kindRules), tc.want, "PUT by "+tc.who)
		wantStatus(t, call(t, w.ts, http.MethodDelete, kindsPath(tc.ns), tc.tok, ""), tc.want, "DELETE by "+tc.who)
	}

	wantStatus(t, opCall(t, w.ts, http.MethodPut, kindsPath("nope"), kindRules), http.StatusNotFound, "operator PUT on a name that does not exist")
	if got := w.ids.scopes.rulesOf("chat"); got != nil {
		t.Fatalf("a refused request stored %+v", got)
	}
}

// A scope that names another tenant does not open the rules: the pin's own
// tenant decides.
func TestScopeDoesNotOpenTheRules(t *testing.T) {
	w := newKindsWorld(t)
	w.ids.scopes.scopes["chat"]["tenant"] = "other"
	wantStatus(t, call(t, w.ts, http.MethodPut, kindsPath("chat"), w.alien, kindRules), http.StatusNotFound, "PUT by the admin named in the scope")
	wantStatus(t, call(t, w.ts, http.MethodPut, kindsPath("chat"), w.admin, kindRules), http.StatusOK, "PUT by the admin of the pin's tenant")
}

// When the directory cannot read the rules, it mints no write ticket. A
// read ticket has no kinds, so it does not need them.
func TestFailedReadOfTheRulesMintsNoTicket(t *testing.T) {
	w := newKindsWorld(t)
	w.setRules(t, "chat", kindRules)
	w.ids.kindsErr = errors.New("pq: secret detail")
	for who, tok := range map[string]string{"owner": w.owner, "admin": w.admin} {
		resp := call(t, w.ts, http.MethodGet, "/auth/ticket?ns=chat&verbs=write", tok, "")
		body := bodyOf(t, resp)
		if resp.StatusCode != http.StatusInternalServerError || strings.Contains(body, "ticket") || strings.Contains(body, "secret") {
			t.Fatalf("%s: %d %s, want a plain 500 with no ticket", who, resp.StatusCode, body)
		}
	}

	wantStatus(t, call(t, w.ts, http.MethodGet, "/auth/ticket?ns=chat&verbs=read", w.owner, ""), http.StatusOK, "read ticket")
}

// A failed grant read mints no ticket. Dave is not the owner and not an
// administrator, so the ticket asks GrantFor. The answer is a plain 500.
// The store's text stays in the log.
func TestGrantForErrorMintsNoTicket(t *testing.T) {
	w := newKindsWorld(t)
	w.grant(t, w.admin, `{"username":"dave","namespace":"chat","access":"read"}`)
	w.ids.grantErr = errors.New("pq: secret detail")
	resp := call(t, w.ts, http.MethodGet, "/auth/ticket?ns=chat&verbs=read", w.grantee, "")
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusInternalServerError || strings.Contains(body, "ticket") || strings.Contains(body, "secret") {
		t.Fatalf("grantee: %d %s, want a plain 500 with no ticket", resp.StatusCode, body)
	}
}

// The rules and the kinds stay through the trash. They go away with the
// namespace, and a new one with the same name starts with none.
func TestKindRulesThroughTrashAndRecreate(t *testing.T) {
	w := newKindsWorld(t)
	w.setRules(t, "chat", kindRules)
	const daveDecides = `{"username":"dave","namespace":"chat","access":"write","kinds":["post.decision"]}`
	w.grant(t, w.admin, daveDecides)

	w.del(t, w.owner, "chat")
	wantStatus(t, call(t, w.ts, http.MethodPut, kindsPath("chat"), w.admin, `{"everyone":[],"by_grant":[]}`), http.StatusConflict, "PUT in the trash")
	wantStatus(t, call(t, w.ts, http.MethodDelete, kindsPath("chat"), w.admin, ""), http.StatusConflict, "DELETE in the trash")
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/chat/restore", w.owner, ""), http.StatusOK, "restore")
	_, kinds := mintKinds(t, w.ts, w.grantee, "chat", "write")
	wantKinds(t, kinds, append(slices.Clone(everyoneKinds), "post.decision"), "dave after the restore")

	w.del(t, w.owner, "chat")
	wantStatus(t, opCall(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/chat/purge", `{"confirm":"chat"}`), http.StatusOK, "purge")
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/chat/restore", w.owner, ""), http.StatusNotFound, "restore after the purge")
	if _, stored := w.ids.scopes.allowedKinds["chat"]; stored {
		t.Fatal("the fake kept the rules of a purged namespace")
	}

	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces", w.owner, `{"namespace":"chat"}`), http.StatusOK, "create again")
	if _, kinds := mintKinds(t, w.ts, w.owner, "chat", "write"); kinds != nil {
		t.Fatalf("a new namespace got the old rules: %q", kinds)
	}
}

// A move to another tenant keeps the rules, and each grant that moves keeps
// its kinds. The reversal puts them back.
func TestKindRulesMoveWithTheNamespace(t *testing.T) {
	ts, ids, _, _ := identityHarnessWithConsole(t, consoleTok)
	sc := setupNamespaceMoveScenario(t, ts, "kinds")
	wantStatus(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner, `{"namespace":"kinds-ns"}`), http.StatusOK, "create")
	wantStatus(t, call(t, ts, http.MethodPut, kindsPath("kinds-ns"), sc.fromAdmin, kindRules), http.StatusOK, "rules")
	wantStatus(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", sc.fromAdmin,
		`{"username":"carol-kinds","namespace":"kinds-ns","access":"write","kinds":["post.decision"]}`), http.StatusOK, "grant")
	want := append(slices.Clone(everyoneKinds), "post.decision")

	resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "",
		`{"from_tenant":"move-from-kinds","to_tenant":"move-to-kinds","namespaces":["kinds-ns"],"owners":{"bob-kinds":"bob2-kinds"},"dry_run":false}`)
	wantStatus(t, resp, http.StatusOK, "move")
	var plan struct {
		BatchID string `json:"batch_id"`
	}
	decode(t, resp, &plan)
	_, kinds := mintKinds(t, ts, sc.granteeTo, "kinds-ns", "write")
	wantKinds(t, kinds, want, "carol after the move")
	_, kinds = mintKinds(t, ts, sc.toOwner, "kinds-ns", "write")
	wantKinds(t, kinds, everyoneKinds, "the new owner")
	wantStatus(t, call(t, ts, http.MethodDelete, kindsPath("kinds-ns"), sc.fromAdmin, ""), http.StatusNotFound, "the old admin")

	wantStatus(t, moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move/"+plan.BatchID+"/reverse", consoleTok, "", `{}`), http.StatusOK, "reverse")
	_, kinds = mintKinds(t, ts, sc.granteeFrom, "kinds-ns", "write")
	wantKinds(t, kinds, want, "carol after the reversal")
	if ids.scopes.rulesOf("kinds-ns") == nil {
		t.Fatal("the reversal lost the rules")
	}
}

// The seat that sponsors an agent writes like the owner, with no grant. It
// gets no by_grant kind without a grant of its own.
func TestSponsorGetsNoByGrantKind(t *testing.T) {
	w := newKindsWorld(t)
	bob, carol := w.seatID(t, "bob"), w.seatID(t, "carol")
	seat := w.ids.memberships[bob]
	seat.SponsorID = &carol // no invitation: the fake answers access "own"
	w.ids.memberships[bob] = seat

	w.setRules(t, "chat", kindRules)
	_, kinds := mintKinds(t, w.ts, w.peer, "chat", "write")
	wantKinds(t, kinds, everyoneKinds, "sponsor")
	wantStatus(t, call(t, w.ts, http.MethodPut, kindsPath("chat"), w.peer, kindRules), http.StatusForbidden, "PUT by the sponsor")

	w.grant(t, w.admin, `{"username":"carol","namespace":"chat","access":"write","kinds":["post.decision"]}`)
	_, kinds = mintKinds(t, w.ts, w.peer, "chat", "write")
	wantKinds(t, kinds, append(slices.Clone(everyoneKinds), "post.decision"), "sponsor with a grant")
}

// An application cannot set the rules or the kinds of a grant, also in the
// tenant that it made. A ticket from act_as has the kinds of the identity
// that the application acts as.
func TestApplicationsAndAllowedKinds(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "kinds-app", "tenant.read")
	_, appTok, _ := exchangeApplication(t, ts, "kinds-app", priv, http.StatusOK)
	wantStatus(t, call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant="+tenant, appTok, `{"namespace":"kinds-app-ns"}`), http.StatusOK, "create")

	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		wantStatus(t, call(t, ts, method, kindsPath("kinds-app-ns")+"?tenant="+tenant, appTok, kindRules), http.StatusForbidden, method+" by the application")
	}

	grants := "/api/v1/tenant/grants?tenant=" + tenant
	body := func(kinds string) string {
		return fmt.Sprintf(`{"username":%q,"namespace":"kinds-app-ns","access":"write"%s}`, target, kinds)
	}

	wantStatus(t, call(t, ts, http.MethodPost, grants, appTok, body(`,"kinds":["post.decision"]`)), http.StatusForbidden, "grant with kinds by the application")
	wantStatus(t, call(t, ts, http.MethodPost, grants, appTok, body("")), http.StatusOK, "grant by the application")

	wantStatus(t, opCall(t, ts, http.MethodPut, kindsPath("kinds-app-ns"), kindRules), http.StatusOK, "rules by the operator")
	wantStatus(t, opCall(t, ts, http.MethodPost, grants, body(`,"kinds":["post.decision"]`)), http.StatusOK, "kinds by the operator")
	// It can read the rules of a namespace that it made.
	if body := bodyOf(t, call(t, ts, http.MethodGet, "/api/v1/tenant/namespaces?tenant="+tenant, appTok, "")); !strings.Contains(body, `"by_grant":["post.ask_merge","post.decision"]`) {
		t.Fatalf("the list of the application does not show the rules: %s", body)
	}

	// The application changes the access later, and the kinds stay.
	wantStatus(t, call(t, ts, http.MethodPost, grants, appTok, body("")), http.StatusOK, "second grant by the application")

	acting, _ := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`,
		assertion.Sign(priv, "kinds-app", time.Now()), tenant, target), http.StatusOK)
	payload, kinds := mintKinds(t, ts, acting, "kinds-app-ns", "write")
	if payload.Sub != target || payload.Act != "kinds-app" {
		t.Fatalf("ticket sub %q act %q", payload.Sub, payload.Act)
	}

	wantKinds(t, kinds, append(slices.Clone(everyoneKinds), "post.decision"), "act_as")
}
