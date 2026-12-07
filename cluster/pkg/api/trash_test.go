package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The namespace trash (trash.go): soft delete with a per-tenant retention
// window. Every test here runs on the identity harness, whose fake trash
// (trash_fake_test.go) carries an injectable clock.

// trashWorld is one tenant (acme) with an admin (alice), an owner (bob),
// a grantee of bob's (dave) and a plain member (carol), plus a second
// tenant (other) with its own admin (mallory).
type trashWorld struct {
	ts                                 *httptest.Server
	ids                                *fakeIdentity
	admin, owner, grantee, peer, alien string
	purge                              func() int
}

func newTrashWorld(t *testing.T) *trashWorld {
	t.Helper()
	ts, ids, _, srv := identityHarnessWithConsole(t, "")
	ok := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("setup %s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	ok(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`), "acme")
	ok(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","display_name":"Other","admin":{"username":"mallory","password":"m"}}`), "other")
	admin, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	for _, u := range []string{"bob", "carol", "dave"} {
		ok(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"`+u+`","password":"`+u+`"}`), "seat "+u)
	}

	w := &trashWorld{ts: ts, ids: ids, admin: admin}
	w.owner, _ = exchange(t, ts, `{"username":"bob","password":"bob"}`, http.StatusOK)
	w.peer, _ = exchange(t, ts, `{"username":"carol","password":"carol"}`, http.StatusOK)
	w.grantee, _ = exchange(t, ts, `{"username":"dave","password":"dave"}`, http.StatusOK)
	w.alien, _ = exchange(t, ts, `{"username":"mallory","password":"m"}`, http.StatusOK)
	w.purge = func() int {
		t.Helper()
		n, err := srv.PurgeDueNamespaces(context.Background())
		if err != nil {
			t.Fatalf("purge sweep: %v", err)
		}

		return n
	}

	return w
}

// create makes a namespace bob owns and shares read with dave.
func (w *trashWorld) create(t *testing.T, ns, displayName string) {
	t.Helper()
	if resp := call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces", w.owner,
		`{"namespace":"`+ns+`","display_name":"`+displayName+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create %s: %d %s", ns, resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, w.ts, http.MethodPost, "/api/v1/tenant/grants", w.owner,
		`{"username":"dave","namespace":"`+ns+`","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant dave on %s: %d %s", ns, resp.StatusCode, bodyOf(t, resp))
	}
}

// trashAnswerBody is DELETE's and the listing's per-namespace shape.
type trashAnswerBody struct {
	Namespace  string    `json:"namespace"`
	DeletedAt  time.Time `json:"deleted_at"`
	DeletedBy  *string   `json:"deleted_by"`
	PurgeAfter time.Time `json:"purge_after"`
	DaysLeft   int       `json:"days_left"`
	Already    bool      `json:"already"`
}

func (w *trashWorld) del(t *testing.T, tok, ns string) trashAnswerBody {
	t.Helper()
	resp := call(t, w.ts, http.MethodDelete, "/api/v1/cluster/namespaces/"+ns, tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete %s: %d %s", ns, resp.StatusCode, bodyOf(t, resp))
	}

	var out trashAnswerBody
	decode(t, resp, &out)
	return out
}

func (w *trashWorld) trashList(t *testing.T, tok string) []trashAnswerBody {
	t.Helper()
	resp := call(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces?deleted=true", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("trash list: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Namespaces []trashAnswerBody `json:"namespaces"`
	}
	decode(t, resp, &out)
	return out.Namespaces
}

func listed(list []trashAnswerBody, ns string) bool {
	for _, rec := range list {
		if rec.Namespace == ns {
			return true
		}
	}

	return false
}

func (w *trashWorld) foundByName(t *testing.T, tok, q string) int {
	t.Helper()
	var out struct {
		Count int `json:"count"`
	}
	decode(t, call(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces?q="+q, tok, ""), &out)
	return out.Count
}

func wantStatus(t *testing.T, resp *http.Response, want int, what string) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("%s: %d %s, want %d", what, resp.StatusCode, bodyOf(t, resp), want)
	}
}

// TestTrashLifecycle: delete -> cordoned (writes 423) and hidden -> read
// by the owner and the admin, nobody else -> restore -> writable, listed
// and shared again.
func TestTrashLifecycle(t *testing.T) {
	w := newTrashWorld(t)
	w.create(t, "life", "Life")
	wantStatus(t, opCall(t, w.ts, http.MethodPost, "/api/v1/cluster/resolve/life", ``), http.StatusOK, "writer resolve before delete")

	before := time.Now()
	got := w.del(t, w.owner, "life")
	if got.Namespace != "life" || got.DeletedAt.Before(before.Add(-time.Second)) || got.DeletedBy == nil {
		t.Fatalf("delete answer: %+v", got)
	}

	if d := got.PurgeAfter.Sub(got.DeletedAt); d != 30*24*time.Hour {
		t.Fatalf("purge_after - deleted_at = %v, want the 30-day default", d)
	}

	// Writes refused for everyone: the writer's resolve and a write ticket.
	wantStatus(t, opCall(t, w.ts, http.MethodPost, "/api/v1/cluster/resolve/life", ``), http.StatusLocked, "writer resolve in the trash")
	wantStatus(t, call(t, w.ts, http.MethodGet, "/auth/ticket?ns=life&verbs=write", w.owner, ""), http.StatusLocked, "owner's write ticket")
	wantStatus(t, call(t, w.ts, http.MethodGet, "/auth/ticket?ns=life&verbs=write", w.admin, ""), http.StatusLocked, "admin's write ticket")

	// Hidden from every listing.
	if n := w.foundByName(t, w.owner, "Life"); n != 0 {
		t.Fatalf("owner's name search still finds the deleted namespace: %d", n)
	}

	if n := w.foundByName(t, w.admin, "Life"); n != 0 {
		t.Fatalf("admin's name search still finds the deleted namespace: %d", n)
	}

	var scoped struct {
		Count int `json:"count"`
	}
	decode(t, call(t, w.ts, http.MethodGet, `/api/v1/cluster/namespaces?scope={"tenant":"acme"}`, w.admin, ""), &scoped)
	if scoped.Count != 0 {
		t.Fatalf("scope search still finds the deleted namespace: %d", scoped.Count)
	}

	// Read: owner and admin yes (record, route, a read ticket — the default
	// verbs narrow to read); grantee and peer get the 404 of no namespace.
	for _, who := range []struct{ name, tok string }{{"owner", w.owner}, {"admin", w.admin}} {
		wantStatus(t, call(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces/life", who.tok, ""), http.StatusOK, who.name+" record")
		wantStatus(t, call(t, w.ts, http.MethodGet, "/api/v1/cluster/route/life", who.tok, ""), http.StatusOK, who.name+" route")
		resp := call(t, w.ts, http.MethodGet, "/auth/ticket?ns=life", who.tok, "")
		wantStatus(t, resp, http.StatusOK, who.name+" default ticket")
		var tk struct {
			Verbs []string `json:"verbs"`
		}
		if decode(t, resp, &tk); len(tk.Verbs) != 1 || tk.Verbs[0] != "read" {
			t.Fatalf("%s ticket on a deleted namespace carries %v, want [read]", who.name, tk.Verbs)
		}
	}

	for _, who := range []struct{ name, tok string }{{"grantee", w.grantee}, {"peer", w.peer}, {"alien", w.alien}} {
		for _, path := range []string{"/api/v1/cluster/namespaces/life", "/api/v1/cluster/route/life", "/auth/ticket?ns=life&verbs=read"} {
			resp := call(t, w.ts, http.MethodGet, path, who.tok, "")
			if resp.StatusCode != http.StatusNotFound && !(who.name == "alien" && resp.StatusCode == http.StatusForbidden) {
				t.Fatalf("%s reads %s on a deleted namespace: %d, want 404", who.name, path, resp.StatusCode)
			}
		}
	}

	// The trash listing: the owner and the admin see it, with days left.
	ownerTrash := w.trashList(t, w.owner)
	if !listed(ownerTrash, "life") || ownerTrash[0].DaysLeft != 30 {
		t.Fatalf("owner's trash: %+v", ownerTrash)
	}

	if !listed(w.trashList(t, w.admin), "life") {
		t.Fatal("admin's trash does not list it")
	}

	for _, who := range []struct{ name, tok string }{{"peer", w.peer}, {"grantee", w.grantee}, {"alien", w.alien}} {
		if listed(w.trashList(t, who.tok), "life") {
			t.Fatalf("%s's trash lists bob's deleted namespace", who.name)
		}
	}

	// Lifecycle changes other than restore and purge are refused.
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/life/uncordon", w.owner, ""), http.StatusConflict, "uncordon in the trash")
	wantStatus(t, call(t, w.ts, http.MethodPatch, "/api/v1/cluster/namespaces/life", w.owner, `{"scope":{"k":"v"}}`), http.StatusConflict, "re-scope in the trash")
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/tenant/grants", w.owner, `{"username":"carol","namespace":"life","access":"read"}`), http.StatusConflict, "grant in the trash")

	// A member who is not the owner cannot restore; neither can a grantee.
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/life/restore", w.peer, ""), http.StatusNotFound, "peer restore")
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/life/restore", w.grantee, ""), http.StatusNotFound, "grantee restore")

	// Restore: writable, listed, and dave's grant is back.
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/life/restore", w.owner, ""), http.StatusOK, "owner restore")
	wantStatus(t, opCall(t, w.ts, http.MethodPost, "/api/v1/cluster/resolve/life", ``), http.StatusOK, "writer resolve after restore")
	wantStatus(t, call(t, w.ts, http.MethodGet, "/auth/ticket?ns=life&verbs=write", w.owner, ""), http.StatusOK, "owner's write ticket after restore")
	wantStatus(t, call(t, w.ts, http.MethodGet, "/auth/ticket?ns=life&verbs=read", w.grantee, ""), http.StatusOK, "grantee's read ticket after restore")
	if n := w.foundByName(t, w.owner, "Life"); n != 1 {
		t.Fatalf("restored namespace not found by name: %d", n)
	}

	if listed(w.trashList(t, w.owner), "life") {
		t.Fatal("restored namespace still in the trash")
	}

	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/life/restore", w.owner, ""), http.StatusNotFound, "restore of a live namespace")
}

// TestTrashRestorePutsTheCordonBack: a namespace cordoned before its
// delete comes back cordoned; one that was not comes back thawed.
func TestTrashRestorePutsTheCordonBack(t *testing.T) {
	w := newTrashWorld(t)
	w.create(t, "frozen", "")
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/frozen/cordon", w.owner, ""), http.StatusOK, "cordon")
	w.del(t, w.owner, "frozen")
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/frozen/restore", w.owner, ""), http.StatusOK, "restore")

	var rec struct {
		Cordoned bool `json:"cordoned"`
	}
	decode(t, call(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces/frozen", w.owner, ""), &rec)
	if !rec.Cordoned {
		t.Fatal("a namespace cordoned before its delete came back uncordoned")
	}

	wantStatus(t, opCall(t, w.ts, http.MethodPost, "/api/v1/cluster/resolve/frozen", ``), http.StatusLocked, "still cordoned after restore")
}

// TestTrashPurgeAfterTheWindow: once purge_after passes, restore answers
// 410 and the sweep purges; after the purge nothing answers for it.
func TestTrashPurgeAfterTheWindow(t *testing.T) {
	w := newTrashWorld(t)
	w.create(t, "old", "")
	w.create(t, "young", "")
	w.del(t, w.owner, "old")

	if n := w.purge(); n != 0 {
		t.Fatalf("sweep purged %d inside the window", n)
	}

	// Thirty-one days on, then delete a second one: only the first is due.
	w.ids.trash.advance(31 * 24 * time.Hour)
	w.del(t, w.owner, "young")
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/old/restore", w.owner, ""), http.StatusGone, "restore after purge_after")

	if n := w.purge(); n != 1 {
		t.Fatalf("sweep purged %d, want 1", n)
	}

	if n := w.purge(); n != 0 {
		t.Fatalf("second sweep purged %d, want 0 (idempotent)", n)
	}

	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/old/restore", w.owner, ""), http.StatusNotFound, "restore after the purge")
	wantStatus(t, opCall(t, w.ts, http.MethodGet, "/api/v1/cluster/route/old", ""), http.StatusNotFound, "route after the purge")
	if listed(w.trashList(t, w.admin), "old") {
		t.Fatal("purged namespace still listed in the trash")
	}

	if !listed(w.trashList(t, w.admin), "young") {
		t.Fatal("the namespace deleted later was purged with it")
	}
}

// TestTrashPurgeNow: purge now needs a namespace already in the trash, a
// tenant admin (or the operator), and a confirm naming it.
func TestTrashPurgeNow(t *testing.T) {
	w := newTrashWorld(t)
	w.create(t, "gone-soon", "Gone Soon")
	purge := func(tok, body string) *http.Response {
		return call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/gone-soon/purge", tok, body)
	}

	wantStatus(t, purge(w.admin, `{"confirm":"gone-soon"}`), http.StatusNotFound, "purge of a live namespace")
	w.del(t, w.owner, "gone-soon")

	wantStatus(t, purge(w.owner, `{"confirm":"gone-soon"}`), http.StatusForbidden, "owner purge (admins only)")
	wantStatus(t, purge(w.grantee, `{"confirm":"gone-soon"}`), http.StatusNotFound, "grantee purge")
	wantStatus(t, purge(w.alien, `{"confirm":"gone-soon"}`), http.StatusNotFound, "other tenant's admin purge")
	wantStatus(t, purge(w.admin, ``), http.StatusBadRequest, "purge with no body")
	wantStatus(t, purge(w.admin, `{}`), http.StatusBadRequest, "purge with no confirm")
	wantStatus(t, purge(w.admin, `{"confirm":"something-else"}`), http.StatusBadRequest, "purge with a wrong confirm")
	wantStatus(t, purge(w.admin, `{"confirm":"Gone Soon"}`), http.StatusOK, "admin purge confirmed by display name")

	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/gone-soon/restore", w.owner, ""), http.StatusNotFound, "restore after purge now")
	if listed(w.trashList(t, w.admin), "gone-soon") {
		t.Fatal("purged namespace still in the trash")
	}

	// The operator purges too, confirmed by id.
	w.create(t, "op-gone", "")
	w.del(t, w.admin, "op-gone")
	wantStatus(t, opCall(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/op-gone/purge", `{"confirm":"op-gone"}`), http.StatusOK, "operator purge")
}

// TestTrashNameStaysTaken: a create naming a namespace in the trash is a
// 409 namespace_deleted with the purge date, inside the tenant; another
// tenant learns nothing beyond the create path's ordinary refusal.
func TestTrashNameStaysTaken(t *testing.T) {
	w := newTrashWorld(t)
	w.create(t, "taken", "")
	deleted := w.del(t, w.owner, "taken")

	resp := call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces", w.owner, `{"namespace":"taken"}`)
	wantStatus(t, resp, http.StatusConflict, "owner re-create")
	var refusal struct {
		Code       string    `json:"code"`
		PurgeAfter time.Time `json:"purge_after"`
	}
	if decode(t, resp, &refusal); refusal.Code != "namespace_deleted" || !refusal.PurgeAfter.Equal(deleted.PurgeAfter) {
		t.Fatalf("re-create refusal: %+v, want namespace_deleted with %v", refusal, deleted.PurgeAfter)
	}

	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces", w.admin, `{"namespace":"taken"}`), http.StatusConflict, "admin re-create")
	resp = call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces", w.alien, `{"namespace":"taken"}`)
	wantStatus(t, resp, http.StatusForbidden, "other tenant's create")
	if body := bodyOf(t, resp); strings.Contains(body, "purge_after") || strings.Contains(body, "namespace_deleted") {
		t.Fatalf("other tenant learned the name's state: %s", body)
	}
}

// TestTrashRetentionSetting: 1..365 days, set by the operator only, read
// by tenant admins; the window in force at deletion is fixed into
// purge_after and a later change never moves it.
func TestTrashRetentionSetting(t *testing.T) {
	w := newTrashWorld(t)
	put := func(days string) *http.Response {
		return opCall(t, w.ts, http.MethodPut, "/api/v1/cluster/tenants/acme/settings", `{"namespace_retention_days":`+days+`}`)
	}

	wantStatus(t, put("0"), http.StatusBadRequest, "0 days")
	wantStatus(t, put("366"), http.StatusBadRequest, "366 days")
	wantStatus(t, put("-3"), http.StatusBadRequest, "negative days")
	wantStatus(t, opCall(t, w.ts, http.MethodPut, "/api/v1/cluster/tenants/acme/settings", `{}`), http.StatusBadRequest, "no value")
	wantStatus(t, opCall(t, w.ts, http.MethodPut, "/api/v1/cluster/tenants/nope/settings", `{"namespace_retention_days":7}`), http.StatusNotFound, "unknown tenant")
	wantStatus(t, put("1"), http.StatusOK, "1 day")
	wantStatus(t, put("365"), http.StatusOK, "365 days")
	wantStatus(t, put("7"), http.StatusOK, "7 days")

	// Never a tenant admin, never a member.
	for _, tok := range []string{w.admin, w.owner, ""} {
		resp := call(t, w.ts, http.MethodPut, "/api/v1/cluster/tenants/acme/settings", tok, `{"namespace_retention_days":90}`)
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			t.Fatalf("a non-operator set the retention: %d", resp.StatusCode)
		}
	}

	// Tenant admins read it; a plain member does not.
	var settings struct {
		Days int `json:"namespace_retention_days"`
	}
	resp := call(t, w.ts, http.MethodGet, "/api/v1/tenant/settings", w.admin, "")
	wantStatus(t, resp, http.StatusOK, "admin reads settings")
	if decode(t, resp, &settings); settings.Days != 7 {
		t.Fatalf("admin read %d days, want 7", settings.Days)
	}

	wantStatus(t, call(t, w.ts, http.MethodGet, "/api/v1/tenant/settings", w.owner, ""), http.StatusForbidden, "member reads settings")

	// Fixed at deletion: 7 days now; raising it later moves nothing.
	w.create(t, "seven", "")
	first := w.del(t, w.owner, "seven")
	if d := first.PurgeAfter.Sub(first.DeletedAt); d != 7*24*time.Hour {
		t.Fatalf("purge window %v, want 7 days", d)
	}

	wantStatus(t, put("90"), http.StatusOK, "90 days")
	w.create(t, "ninety", "")
	second := w.del(t, w.owner, "ninety")
	if d := second.PurgeAfter.Sub(second.DeletedAt); d != 90*24*time.Hour {
		t.Fatalf("purge window %v, want 90 days", d)
	}

	for _, rec := range w.trashList(t, w.admin) {
		if rec.Namespace == "seven" && !rec.PurgeAfter.Equal(first.PurgeAfter) {
			t.Fatalf("raising the retention moved an existing purge date: %v -> %v", first.PurgeAfter, rec.PurgeAfter)
		}
	}

	// Idempotent delete keeps the original dates.
	if again := w.del(t, w.owner, "seven"); !again.Already || !again.PurgeAfter.Equal(first.PurgeAfter) {
		t.Fatalf("second delete: %+v", again)
	}
}

// TestTrashCrossTenant: tenant B never sees, restores or purges tenant
// A's deleted namespace — the uniform 404 throughout.
func TestTrashCrossTenant(t *testing.T) {
	w := newTrashWorld(t)
	w.create(t, "acme-secret", "Secret")
	w.del(t, w.owner, "acme-secret")

	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/acme-secret/restore", w.alien, ""), http.StatusNotFound, "foreign restore")
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/acme-secret/purge", w.alien, `{"confirm":"acme-secret"}`), http.StatusNotFound, "foreign purge")
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/no-such-ns/restore", w.alien, ""), http.StatusNotFound, "restore of nothing")
	unknown := bodyOf(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/no-such-ns/restore", w.alien, ""))
	foreign := bodyOf(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces/acme-secret/restore", w.alien, ""))
	if unknown != foreign {
		t.Fatalf("foreign restore answers differently from an unknown name:\n%s\n%s", foreign, unknown)
	}

	wantStatus(t, call(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces/acme-secret", w.alien, ""), http.StatusNotFound, "foreign record")
	if listed(w.trashList(t, w.alien), "acme-secret") {
		t.Fatal("foreign trash lists acme's namespace")
	}

	// The operator names the tenant; a different tenant's trash is not acme's.
	var opTrash struct {
		Namespaces []trashAnswerBody `json:"namespaces"`
	}
	decode(t, opCall(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces?deleted=true&tenant=other", ""), &opTrash)
	if listed(opTrash.Namespaces, "acme-secret") {
		t.Fatal("operator's listing of other's trash shows acme's namespace")
	}

	decode(t, opCall(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces?deleted=true&tenant=acme", ""), &opTrash)
	if !listed(opTrash.Namespaces, "acme-secret") {
		t.Fatal("operator's listing of acme's trash misses it")
	}
}

// TestTrashApplications: an application's delete goes to the trash too;
// its own list hides it, ?deleted=true lists it, the name stays taken, it
// may restore what it deleted, and another application may not.
func TestTrashApplications(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "trash-app", []string{"tenant.create", "member.create", "tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "trash-app", priv, http.StatusOK)
	otherPriv, _ := seatApplication(t, ts, "trash-app-2", []string{"tenant.create", "member.create", "tenant.read"})
	_, other, _ := exchangeApplication(t, ts, "trash-app-2", otherPriv, http.StatusOK)

	wantStatus(t, call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"trash-app-t","display_name":"T","admin":{"username":"trash-app-admin","password":""}}`), http.StatusOK, "own tenant")
	wantStatus(t, call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=trash-app-t", tok, `{"namespace":"app-ns"}`), http.StatusOK, "create")

	resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/namespaces/app-ns?tenant=trash-app-t", tok, "")
	wantStatus(t, resp, http.StatusOK, "app delete")
	var deleted trashAnswerBody
	if decode(t, resp, &deleted); deleted.PurgeAfter.IsZero() {
		t.Fatal("app delete answered no purge_after")
	}

	var list struct {
		Namespaces []trashAnswerBody `json:"namespaces"`
	}
	decode(t, call(t, ts, http.MethodGet, "/api/v1/tenant/namespaces?tenant=trash-app-t", tok, ""), &list)
	if listed(list.Namespaces, "app-ns") {
		t.Fatal("application's own list still shows its deleted namespace")
	}

	decode(t, call(t, ts, http.MethodGet, "/api/v1/tenant/namespaces?tenant=trash-app-t&deleted=true", tok, ""), &list)
	if !listed(list.Namespaces, "app-ns") {
		t.Fatal("application's trash list misses its deleted namespace")
	}

	wantStatus(t, call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=trash-app-t", tok, `{"namespace":"app-ns"}`), http.StatusConflict, "app re-create")
	wantStatus(t, call(t, ts, http.MethodPatch, "/api/v1/tenant/namespaces/app-ns?tenant=trash-app-t", tok, `{"display_name":"x"}`), http.StatusConflict, "app relabel in the trash")

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces/app-ns/restore?tenant=trash-app-t", other, "")
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusNotFound {
		t.Fatalf("another application restored it: %d", resp.StatusCode)
	}

	wantStatus(t, call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces/app-ns/restore?tenant=trash-app-t", tok, ""), http.StatusOK, "app restore")
	decode(t, call(t, ts, http.MethodGet, "/api/v1/tenant/namespaces?tenant=trash-app-t", tok, ""), &list)
	if !listed(list.Namespaces, "app-ns") {
		t.Fatal("restored namespace missing from the application's list")
	}

	// Applications never purge: the cluster route refuses their seat.
	call(t, ts, http.MethodDelete, "/api/v1/tenant/namespaces/app-ns?tenant=trash-app-t", tok, "")
	resp = call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/app-ns/purge?tenant=trash-app-t", tok, `{"confirm":"app-ns"}`)
	if resp.StatusCode/100 == 2 {
		t.Fatalf("an application purged: %d", resp.StatusCode)
	}
}
