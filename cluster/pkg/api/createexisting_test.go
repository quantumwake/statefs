package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// A create that names an EXISTING namespace answers what the record route
// (GET /api/v1/cluster/namespaces/{ns}) answers: the record to a caller
// that may read it, and the create path's plain 403 with no record to
// anyone else (namespaces.go reuseExistingNamespace; PERMISSIONS §5.1,
// matrix finding MX-1). Before this rule a member of the same tenant with
// no grant got 200 with the scope, display name and placement of a
// namespace the record route hides from it.

// createWorld is trashWorld (acme: alice admin, bob owner, carol peer,
// dave read-granted; other: mallory) plus two sponsors and one more owner:
//
//	bobs     owned by bob; dave holds a read grant; sam sponsors bob with `own`
//	tinas    owned by tina; rita sponsors tina with `read`
//	opmade   made by the operator for acme: no owner, no creator
type createWorld struct {
	*trashWorld
	ownSponsor, readSponsor, tina string
	nodeID                        string
}

const (
	createSecretName  = "Zephyr Board Minutes"
	createSecretScope = "zephyr-scope-value"
)

func newCreateWorld(t *testing.T) *createWorld {
	t.Helper()
	w := &createWorld{trashWorld: newTrashWorld(t)}
	for _, u := range []string{"sam", "rita", "tina"} {
		wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/tenant/members", w.admin, `{"username":"`+u+`","password":"`+u+`"}`), http.StatusOK, "seat "+u)
	}

	w.ownSponsor, _ = exchange(t, w.ts, `{"username":"sam","password":"sam"}`, http.StatusOK)
	w.readSponsor, _ = exchange(t, w.ts, `{"username":"rita","password":"rita"}`, http.StatusOK)
	w.tina, _ = exchange(t, w.ts, `{"username":"tina","password":"tina"}`, http.StatusOK)

	resp := call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces", w.owner,
		`{"namespace":"bobs","display_name":"`+createSecretName+`","scope":{"project":"`+createSecretScope+`"}}`)
	wantStatus(t, resp, http.StatusOK, "bob creates bobs")
	var born struct {
		NodeID string `json:"node_id"`
	}
	decode(t, resp, &born)
	if born.NodeID == "" {
		t.Fatal("create answer carries no node_id")
	}

	w.nodeID = born.NodeID
	w.grant(t, w.owner, `{"username":"dave","namespace":"bobs","access":"read"}`)
	wantStatus(t, call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces", w.tina, `{"namespace":"tinas"}`), http.StatusOK, "tina creates tinas")
	wantStatus(t, opCall(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"opmade","scope":{"tenant":"acme"}}`), http.StatusOK, "operator creates opmade")

	w.sponsor(t, "bob", "sam", "")
	w.sponsor(t, "tina", "rita", "read")
	return w
}

// sponsor makes sponsorUser the sponsor of ownerUser. access "" leaves no
// invitation, which SponsorOf answers as `own` (as the store does).
func (w *createWorld) sponsor(t *testing.T, ownerUser, sponsorUser, access string) {
	t.Helper()
	ownerID, sponsorID := w.seatID(t, ownerUser), w.seatID(t, sponsorUser)
	seat := w.ids.memberships[ownerID]
	seat.SponsorID = &sponsorID
	seat.InvitedBy = nil
	if access != "" {
		invID := "inv-" + ownerUser + "-" + access
		w.ids.invites["hash-"+invID] = fakeInvite{Invitation: postgres.Invitation{ID: invID, SponsorAccess: access}, hash: "hash-" + invID}
		seat.InvitedBy = &invID
	}

	w.ids.memberships[ownerID] = seat
}

// createAs posts the idempotent create of ns as one actor ("OP" = the
// cluster token) and answers the status and body.
func (w *createWorld) createAs(t *testing.T, tok, ns string) (int, string) {
	t.Helper()
	if tok == "OP" {
		resp := opCall(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"`+ns+`"}`)
		return resp.StatusCode, bodyOf(t, resp)
	}

	resp := call(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces", tok, `{"namespace":"`+ns+`"}`)
	return resp.StatusCode, bodyOf(t, resp)
}

// recordAs reads ns's record as one actor and answers the status.
func (w *createWorld) recordAs(t *testing.T, tok, ns string) int {
	t.Helper()
	if tok == "OP" {
		return opCall(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces/"+ns, "").StatusCode
	}

	return call(t, w.ts, http.MethodGet, "/api/v1/cluster/namespaces/"+ns, tok, "").StatusCode
}

func (w *createWorld) actors() []struct{ name, tok string } {
	return []struct{ name, tok string }{
		{"owner", w.owner}, {"admin", w.admin}, {"grantee", w.grantee},
		{"ownSponsor", w.ownSponsor}, {"readSponsor", w.readSponsor},
		{"peer", w.peer}, {"foreign", w.alien}, {"operator", "OP"},
	}
}

// TestCreateExistingAnswersLikeTheRecord is the table: who gets the
// record back from a create of an existing name, and who gets 403.
func TestCreateExistingAnswersLikeTheRecord(t *testing.T) {
	w := newCreateWorld(t)
	for _, tc := range []struct {
		name, tok, ns string
		want          int
	}{
		{"owner", w.owner, "bobs", http.StatusOK},
		{"admin", w.admin, "bobs", http.StatusOK},
		{"grantee (read)", w.grantee, "bobs", http.StatusOK},
		{"own sponsor", w.ownSponsor, "bobs", http.StatusOK},
		{"peer, no path", w.peer, "bobs", http.StatusForbidden},
		{"read sponsor of another owner, no path", w.readSponsor, "bobs", http.StatusForbidden},
		{"foreign tenant", w.alien, "bobs", http.StatusForbidden},
		{"operator", "OP", "bobs", http.StatusOK},
	} {
		got, body := w.createAs(t, tc.tok, tc.ns)
		if got != tc.want {
			t.Fatalf("%s: create of existing %s = %d %s, want %d", tc.name, tc.ns, got, body, tc.want)
		}

		if got == http.StatusOK && (!strings.Contains(body, createSecretScope) || !strings.Contains(body, `"existing":true`)) {
			t.Fatalf("%s: 200 without the record: %s", tc.name, body)
		}

		if got == http.StatusOK {
			continue
		}

		for _, secret := range []string{createSecretName, createSecretScope, `"` + w.nodeID + `"`, "node_id", "base_url", "display_name", "scope"} {
			if strings.Contains(body, secret) {
				t.Fatalf("%s: the refusal carries %q: %s", tc.name, secret, body)
			}
		}
	}

	// The read sponsor of tina's namespace: whatever the record route says.
	got, body := w.createAs(t, w.readSponsor, "tinas")
	record := w.recordAs(t, w.readSponsor, "tinas")
	if (got == http.StatusOK) != (record == http.StatusOK) {
		t.Fatalf("read sponsor: create %d %s, record %d — they must agree", got, body, record)
	}

	// MX-2: an operator-made pin of acme is tenant-wide, as the record is.
	for _, who := range []struct{ name, tok string }{{"peer", w.peer}, {"owner", w.owner}} {
		if got, body := w.createAs(t, who.tok, "opmade"); got != http.StatusOK {
			t.Fatalf("%s: create of the operator's acme pin = %d %s, want 200 (the record is tenant-wide)", who.name, got, body)
		}
	}

	if got, _ := w.createAs(t, w.alien, "opmade"); got != http.StatusForbidden {
		t.Fatalf("foreign tenant: create of acme's operator pin = %d, want 403", got)
	}
}

// TestCreateExistingMatchesRecordForEveryActor is the property: for each
// actor and each namespace, the create of the existing name answers 200
// exactly when the record route answers 200. Every actor here holds
// write; a read-only key is refused the create by its caps first.
func TestCreateExistingMatchesRecordForEveryActor(t *testing.T) {
	w := newCreateWorld(t)
	for _, ns := range []string{"bobs", "tinas", "opmade"} {
		for _, a := range w.actors() {
			record := w.recordAs(t, a.tok, ns)
			got, body := w.createAs(t, a.tok, ns)
			if (got == http.StatusOK) != (record == http.StatusOK) {
				t.Errorf("%s on %s: create %d %s, record %d — create must answer 200 iff the record does", a.name, ns, got, body, record)
			}
		}
	}
}

// TestCreateExistingTrashedNameStaysQuiet: a seat with no path to a
// trashed namespace learns nothing about it from a create — not that the
// name is in the trash, and not the purge date. The owner still gets the
// 409 with the date.
func TestCreateExistingTrashedNameStaysQuiet(t *testing.T) {
	w := newCreateWorld(t)
	deleted := w.del(t, w.owner, "bobs")
	for _, who := range []struct{ name, tok string }{{"peer", w.peer}, {"grantee", w.grantee}} {
		got, body := w.createAs(t, who.tok, "bobs")
		if got != http.StatusForbidden || strings.Contains(body, "namespace_deleted") || strings.Contains(body, "purge_after") {
			t.Fatalf("%s: create of a trashed name it cannot see = %d %s, want a plain 403", who.name, got, body)
		}
	}

	got, body := w.createAs(t, w.owner, "bobs")
	if got != http.StatusConflict || !strings.Contains(body, "namespace_deleted") || !strings.Contains(body, deleted.PurgeAfter.UTC().Format("2006-01-02")) {
		t.Fatalf("owner: create of its trashed name = %d %s, want 409 namespace_deleted with the date", got, body)
	}
}

// TestTrashListFollowsTheTrashedRecord: the trash list shows a namespace
// to exactly the seats that may read its trashed record. An `own` sponsor
// sees it in both; a `read` sponsor in neither (trashVisibleTo). It runs
// twice: with the fake store narrowing as the real store does, and with a
// store that answers the whole tenant's trash, so the API's own filter
// (trashVisibleOnly) is proven to hold the wall alone.
func TestTrashListFollowsTheTrashedRecord(t *testing.T) {
	for _, storeNarrows := range []bool{true, false} {
		w := newCreateWorld(t)
		w.ids.trash.ignoreViewer = !storeNarrows
		w.del(t, w.owner, "bobs")
		w.del(t, w.tina, "tinas")
		for _, tc := range []struct {
			name, tok, ns string
			want          bool
		}{
			{"own sponsor", w.ownSponsor, "bobs", true},
			{"read sponsor", w.readSponsor, "tinas", false},
			{"owner", w.owner, "bobs", true},
			{"grantee", w.grantee, "bobs", false},
			{"peer", w.peer, "bobs", false},
		} {
			inList := listed(w.trashList(t, tc.tok), tc.ns)
			record := w.recordAs(t, tc.tok, tc.ns) == http.StatusOK
			if inList != tc.want || record != tc.want {
				t.Fatalf("store narrows=%v, %s on trashed %s: listed=%v record=%v, want both %v", storeNarrows, tc.name, tc.ns, inList, record, tc.want)
			}
		}
	}
}

// TestOperatorTenantPinWithNoScope: the operator makes a pin with
// ?tenant=acme and no scope, so the scope blob does not name the tenant.
// The pin's tenant_id does. The ticket, the record and the create of the
// existing name agree for every actor: 200 inside acme (the pin has no
// owner and no creator, so it is tenant-wide), refused outside it. A pin
// with no tenant at all stays refused to every bearer on all three.
func TestOperatorTenantPinWithNoScope(t *testing.T) {
	w := newCreateWorld(t)
	wantStatus(t, opCall(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"opnoscope"}`), http.StatusOK, "operator pin for acme, no scope")
	wantStatus(t, opCall(t, w.ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"opnotenant"}`), http.StatusOK, "operator pin, no tenant")
	// The store has ONE pin row: it exists for NamespaceOwner and for
	// NamespaceMetaOf (scope NULL) as soon as the namespace is pinned. The
	// fakes keep the identity and the scope facts apart and record them
	// only when a value is written, so the test plants what the row holds.
	// TestOperatorTenantPinWithNoScopePG checks the same on Postgres.
	w.ids.scopes.scopes["opnoscope"] = nil
	w.ids.scopes.scopes["opnotenant"] = nil
	w.ids.owners["opnotenant"] = [2]string{"", ""}
	ticket := func(tok, ns string) int {
		t.Helper()
		return call(t, w.ts, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=read", tok, "").StatusCode
	}

	for _, tc := range []struct {
		name, tok, ns string
		want          bool
	}{
		{"admin", w.admin, "opnoscope", true},
		{"member (bob)", w.owner, "opnoscope", true},
		{"peer (carol)", w.peer, "opnoscope", true},
		{"grantee (dave)", w.grantee, "opnoscope", true},
		{"foreign", w.alien, "opnoscope", false},
		{"admin", w.admin, "opnotenant", false},
		{"member (bob)", w.owner, "opnotenant", false},
		{"foreign", w.alien, "opnotenant", false},
	} {
		tk, rec := ticket(tc.tok, tc.ns), w.recordAs(t, tc.tok, tc.ns)
		created, body := w.createAs(t, tc.tok, tc.ns)
		got := []bool{tk == http.StatusOK, rec == http.StatusOK, created == http.StatusOK}
		for i, what := range []string{"ticket", "record", "create"} {
			if got[i] != tc.want {
				t.Errorf("%s on %s: ticket %d, record %d, create %d %s — %s should be 200=%v", tc.name, tc.ns, tk, rec, created, body, what, tc.want)
			}
		}
	}
}

// mintKey mints an api key for username with exactly caps, minted by
// minter, and answers its acting token.
func (w *createWorld) mintKey(t *testing.T, minter, username string, caps ...string) string {
	t.Helper()
	resp := call(t, w.ts, http.MethodPost, "/api/v1/tenant/authenticators", minter,
		`{"username":"`+username+`","kind":"api_key","label":"k","caps":[`+quoteAll(caps)+`]}`)
	wantStatus(t, resp, http.StatusOK, "mint key "+username+" "+strings.Join(caps, ","))
	var out struct {
		Key string `json:"key"`
	}
	decode(t, resp, &out)
	tok, _ := exchange(t, w.ts, `{"api_key":"`+out.Key+`"}`, http.StatusOK)
	return tok
}

// TestRecordRoutesNeedTheReadCapability: the record, its columns and its
// index detail read one namespace, so a bearer needs the read capability,
// as for a read ticket. A key minted with manage alone (the admin's) or
// write alone (the owner's) gets 403 on all three; a read key of the owner
// gets the record and the index detail, as it gets a read ticket. The
// operator is unchanged.
func TestRecordRoutesNeedTheReadCapability(t *testing.T) {
	w := newCreateWorld(t)
	routes := []string{
		"/api/v1/cluster/namespaces/bobs",
		"/api/v1/cluster/namespaces/bobs/columns",
		"/api/v1/cluster/namespaces/bobs/indexes",
	}
	ticket := func(tok string) int {
		t.Helper()
		return call(t, w.ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=read", tok, "").StatusCode
	}

	for _, k := range []struct{ name, tok string }{
		{"admin key [manage]", w.mintKey(t, w.admin, "alice", "manage")},
		{"owner key [write]", w.mintKey(t, w.owner, "bob", "write")},
	} {
		if got := ticket(k.tok); got != http.StatusForbidden {
			t.Fatalf("%s: read ticket = %d, want 403", k.name, got)
		}

		for _, path := range routes {
			resp := call(t, w.ts, http.MethodGet, path, k.tok, "")
			body := bodyOf(t, resp)
			if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "lacks the read capability") {
				t.Errorf("%s: GET %s = %d %s, want 403 lacks the read capability", k.name, path, resp.StatusCode, body)
			}
		}
	}

	reader := w.mintKey(t, w.owner, "bob", "read")
	if got := ticket(reader); got != http.StatusOK {
		t.Fatalf("owner key [read]: read ticket = %d, want 200", got)
	}

	for _, path := range routes {
		got := call(t, w.ts, http.MethodGet, path, reader, "").StatusCode
		// The columns route asks a member, and this harness runs none
		// (503); it must get past the capability check, not 403.
		if got == http.StatusForbidden || (got != http.StatusOK && !strings.HasSuffix(path, "/columns")) {
			t.Errorf("owner key [read]: GET %s = %d, want 200 (columns: past the wall)", path, got)
		}
	}

	for _, path := range routes {
		if got := opCall(t, w.ts, http.MethodGet, path, "").StatusCode; got == http.StatusForbidden {
			t.Errorf("operator: GET %s = 403", path)
		}
	}
}

// TestCreateExistingWriteOnlyKeyGetsNoRecord: a key with write but not
// read keeps its idempotent create (200), but the answer carries only the
// name and existing:true — no scope, display name, durability, indexes
// or placement, since the record route refuses that key. A key with read
// and write still gets the full record.
func TestCreateExistingWriteOnlyKeyGetsNoRecord(t *testing.T) {
	w := newCreateWorld(t)
	writeOnly := w.mintKey(t, w.owner, "bob", "write")
	got, body := w.createAs(t, writeOnly, "bobs")
	if got != http.StatusOK {
		t.Fatalf("owner key [write]: create of existing bobs = %d %s, want 200", got, body)
	}

	var answer map[string]any
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatalf("answer %s: %v", body, err)
	}

	if len(answer) != 2 || answer["namespace"] != "bobs" || answer["existing"] != true {
		t.Fatalf("owner key [write]: create answer = %s, want only {namespace, existing}", body)
	}

	readWrite := w.mintKey(t, w.owner, "bob", "read", "write")
	got, body = w.createAs(t, readWrite, "bobs")
	if got != http.StatusOK || !strings.Contains(body, createSecretScope) || !strings.Contains(body, `"node_id"`) {
		t.Fatalf("owner key [read,write]: create of existing bobs = %d %s, want 200 with the record", got, body)
	}
}
