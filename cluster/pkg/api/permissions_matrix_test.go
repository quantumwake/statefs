package api_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/assertion"
)

// The permission matrix (docs/cluster/PERMISSIONS.md): every actor kind
// against every permission-bearing route, with the exact expectation.
// A hole is a row that passes when it must be refused; an over-reach is
// a row refused when it must pass. Both fail this test.
//
// Actors live in tenant acme unless noted:
//
//	op        the cluster token (?tenant=acme where the route needs it)
//	adminPw   alice, admin seat, password (read,write,own,manage)
//	adminRO   alice, admin seat, api key [read]
//	adminMg   alice, admin seat, api key [manage]  (no read/write/own — manage implies own)
//	ownerPw   bob, member, password — OWNS the namespaces under test
//	ownerRW   bob, api key [read,write]            (no own)
//	ownerRO   bob, api key [read]
//	ownerOwn  bob, api key [own]                   (no read/write)
//	peer      carol, member, password, no grant
//	peerR     dave, member, password, read grant on bobs
//	peerW     erin, member, password, write grant on bobs
//	mgrNoAdm  frank, member (NOT admin), api key [read,write,own,manage]
//	foreign   mallory, admin of tenant other, password
//	none      no credential
//	junk      a garbage bearer
//
// Identity-provider sessions (an id_token's acting token) are not
// actors here: this fake store keeps no accounts. Their matrix for the
// durable-credential routes, sponsored agents included (RFC-0031
// phase 2), is TestSponsoredAgentPermissionMatrix (sponsors_test.go),
// against Postgres.
func TestPermissionMatrix(t *testing.T) {
	ts, _, _ := identityHarness(t)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("setup %s: %d", what, resp.StatusCode)
		}
	}

	// ── setup ──
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`), "acme")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","display_name":"Other","admin":{"username":"mallory","password":"m"}}`), "other")
	adminPw, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	for _, u := range []string{"bob", "carol", "dave", "erin", "frank", "tina"} {
		must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", adminPw, `{"username":"`+u+`","password":"`+u+`"}`), "seat "+u)
	}

	key := func(minter, username string, caps ...string) string {
		t.Helper()
		body := fmt.Sprintf(`{"username":%q,"kind":"api_key","label":"k","caps":[%s]}`, username, quoteAll(caps))
		resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", minter, body)
		must(resp, "key "+username+" "+strings.Join(caps, ","))
		var out struct {
			Key string `json:"key"`
		}
		decode(t, resp, &out)
		tok, _ := exchange(t, ts, `{"api_key":"`+out.Key+`"}`, http.StatusOK)
		return tok
	}

	ownerPw, _ := exchange(t, ts, `{"username":"bob","password":"bob"}`, http.StatusOK)
	peer, _ := exchange(t, ts, `{"username":"carol","password":"carol"}`, http.StatusOK)
	peerR, _ := exchange(t, ts, `{"username":"dave","password":"dave"}`, http.StatusOK)
	peerW, _ := exchange(t, ts, `{"username":"erin","password":"erin"}`, http.StatusOK)
	foreign, _ := exchange(t, ts, `{"username":"mallory","password":"m"}`, http.StatusOK)
	adminRO := key(adminPw, "alice", "read")
	adminMg := key(adminPw, "alice", "manage")
	ownerRW := key(ownerPw, "bob", "read", "write")
	ownerRO := key(ownerPw, "bob", "read")
	ownerOwn := key(ownerPw, "bob", "own")
	mgrNoAdm := key(adminPw, "frank", "read", "write", "own", "manage")
	junk := "eyJhbGciOiJIUzI1NiJ9.e30.junk"

	// Applications (RFC-0019): a cluster seat, never a tenant seat and
	// never is_admin, so it must be refused on every route below — none
	// of them is reachable with its scope vocabulary or by ?tenant=acme
	// alone (a foreign application needs its OWN tenant named to get
	// anywhere, which none of these routes give it).
	appAllPriv, _ := seatApplication(t, ts, "app-all", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	_, appAll, _ := exchangeApplication(t, ts, "app-all", appAllPriv, http.StatusOK)
	appReadPriv, _ := seatApplication(t, ts, "app-read", []string{"tenant.read"})
	_, appRead, _ := exchangeApplication(t, ts, "app-read", appReadPriv, http.StatusOK)
	appRevokedPriv, _ := seatApplication(t, ts, "app-revoked", []string{"tenant.read"})
	_, appRevoked, _ := exchangeApplication(t, ts, "app-revoked", appRevokedPriv, http.StatusOK)
	must(opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/app-revoked?tenant=_cluster", ""), "revoke app-revoked")
	appForeignPriv, _ := seatApplication(t, ts, "app-foreign", []string{"tenant.create", "member.create", "enroll.mint"})
	_, appForeign, _ := exchangeApplication(t, ts, "app-foreign", appForeignPriv, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", appForeign,
		`{"slug":"app-foreign-own","display_name":"x","admin":{"username":"app-foreign-admin","password":""}}`), "app-foreign creates its own tenant")

	// F3 (RFC-0019 review): a cluster seat holding ONLY write (the node
	// plane's own floor, RFC-0015 §3) — never a tenant seat, and refused
	// on every tenant-plane route below just as thoroughly as an
	// application, but for a different reason: no scope at all, not a
	// narrower one.
	wClusterPriv := seatClusterService(t, ts, "w-cluster-seat", []string{"write"})
	_, wCluster, _ := exchangeApplication(t, ts, "w-cluster-seat", wClusterPriv, http.StatusOK)

	actors := []struct{ name, tok string }{
		{"op", "OP"}, {"adminPw", adminPw}, {"adminRO", adminRO}, {"adminMg", adminMg},
		{"ownerPw", ownerPw}, {"ownerRW", ownerRW}, {"ownerRO", ownerRO}, {"ownerOwn", ownerOwn},
		{"peer", peer}, {"peerR", peerR}, {"peerW", peerW}, {"mgrNoAdm", mgrNoAdm},
		{"foreign", foreign}, {"none", ""}, {"junk", junk},
		{"appAll", appAll}, {"appRead", appRead}, {"appRevoked", appRevoked}, {"appForeign", appForeign},
		{"wCluster", wCluster},
	}

	// bob owns every namespace under test; one is operator-created (unowned).
	for _, ns := range []string{"bobs", "cordon-ns", "del-ns", "del-ns-op", "trash-ns", "purge-ns"} {
		must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", ownerPw, `{"namespace":"`+ns+`"}`), "create "+ns)
	}
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"unowned","scope":{"tenant":"acme"}}`), "create unowned")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/grants", ownerPw, `{"username":"dave","namespace":"bobs","access":"read"}`), "grant dave")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/grants", ownerPw, `{"username":"erin","namespace":"bobs","access":"write"}`), "grant erin")

	// An application must name ?tenant= to reach the tenant plane at all
	// (RFC-0019 §6.3); naming acme (which none of them created) is what
	// lets the matrix exercise its REAL refusal — confinement (403) —
	// rather than the unrelated "you forgot ?tenant=" (400) every route
	// below would otherwise answer first.
	appActors := map[string]bool{appAll: true, appRead: true, appRevoked: true, appForeign: true, wCluster: true}

	// send performs a request as an actor: op uses the cluster token (and
	// names the tenant on tenant-plane routes), others a bearer.
	send := func(tok, method, path, body string) *http.Response {
		t.Helper()
		if tok == "OP" || appActors[tok] {
			if strings.HasPrefix(path, "/api/v1/tenant/") || strings.HasPrefix(path, "/api/v1/cluster/namespaces") {
				sep := "?"
				if strings.Contains(path, "?") {
					sep = "&"
				}

				path += sep + "tenant=acme"
			}

			if tok == "OP" {
				return opCall(t, ts, method, path, body)
			}
		}

		return call(t, ts, method, path, tok, body)
	}

	// resetBobsIndexes declares exactly by_seq on bobs, as the operator.
	resetBobsIndexes := func() {
		t.Helper()
		must(opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/bobs/indexes",
			`{"indexes":[{"name":"by_seq","type":"btree","column":"seq"}]}`), "reset bobs indexes")
	}

	// A row: route + the set of actors that must PASS; every other actor
	// must be refused (401/403/404). "skip" actors are not asserted.
	type row struct {
		name, method, path, body string
		pass                     []string
		skip                     []string
		before                   func() // re-arm state a mutating row consumes
	}
	rows := []row{
		// ── data + lifecycle on a namespace bob owns ──
		{"create namespace (write)", http.MethodPost, "/api/v1/cluster/namespaces", `{}`,
			[]string{"op", "adminPw", "ownerPw", "ownerRW", "peer", "peerR", "peerW", "mgrNoAdm", "foreign"}, nil, nil},
		{"re-scope bobs (owner∧own ∨ admin∧manage)", http.MethodPatch, "/api/v1/cluster/namespaces/bobs", `{"scope":{"k":"v"}}`,
			[]string{"op", "adminPw", "adminMg", "ownerPw", "ownerOwn"}, nil, nil},
		{"durability bobs", http.MethodPost, "/api/v1/cluster/namespaces/bobs/durability", `{"mode":"sync"}`,
			[]string{"op", "adminPw", "adminMg", "ownerPw", "ownerOwn"}, nil, nil},
		{"declare indexes on bobs (same rule as durability)", http.MethodPatch, "/api/v1/cluster/namespaces/bobs/indexes",
			`{"indexes":[{"name":"by_seq","type":"btree","column":"seq"}]}`,
			[]string{"op", "adminPw", "adminMg", "ownerPw", "ownerOwn"}, nil, nil},
		// The allowed kinds (RFC-0035) do NOT follow the lifecycle rule: an
		// owner is refused, with each capability. So is an application.
		{"set allowed kinds on bobs (admin∧manage, never the owner)", http.MethodPut, "/api/v1/cluster/namespaces/bobs/allowed-kinds",
			`{"everyone":["post.comment"],"by_grant":["post.decision"]}`,
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		{"remove the allowed kinds of bobs (the same)", http.MethodDelete, "/api/v1/cluster/namespaces/bobs/allowed-kinds", "",
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		{"set allowed kinds on unowned", http.MethodPut, "/api/v1/cluster/namespaces/unowned/allowed-kinds", `{"everyone":[],"by_grant":[]}`,
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		{"grant write with kinds on bobs → erin (admin∧manage, never the owner)", http.MethodPost, "/api/v1/tenant/grants",
			`{"username":"erin","namespace":"bobs","access":"write","kinds":["post.decision"]}`,
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		// One index at a time (indexmanage.go): the SAME rule as the
		// wholesale declaration above. A peer holding a write grant still
		// may not add, drop, or rebuild an index. Each row puts by_seq
		// back first, so every actor meets the same declaration.
		{"add an index on bobs", http.MethodPost, "/api/v1/cluster/namespaces/bobs/indexes",
			`{"name":"by_new","type":"hash","column":"x"}`,
			[]string{"op", "adminPw", "adminMg", "ownerPw", "ownerOwn"}, nil, resetBobsIndexes},
		{"drop an index on bobs", http.MethodDelete, "/api/v1/cluster/namespaces/bobs/indexes/by_seq", "",
			[]string{"op", "adminPw", "adminMg", "ownerPw", "ownerOwn"}, nil, resetBobsIndexes},
		{"rebuild an index on bobs", http.MethodPost, "/api/v1/cluster/namespaces/bobs/indexes/by_seq/rebuild", "",
			[]string{"op", "adminPw", "adminMg", "ownerPw", "ownerOwn"}, nil, resetBobsIndexes},
		// The index detail and the column list are read under the record
		// route's wall: whoever may read bobs's record may read them. All
		// three need the read capability, as a read ticket does, so the
		// manage-only and own-only keys are refused (bearerMayRead).
		{"index detail bobs (record wall)", http.MethodGet, "/api/v1/cluster/namespaces/bobs/indexes", "",
			[]string{"op", "adminPw", "adminRO", "ownerPw", "ownerRW", "ownerRO", "peerR", "peerW"}, nil, nil},
		{"columns of bobs (record wall)", http.MethodGet, "/api/v1/cluster/namespaces/bobs/columns", "",
			[]string{"op", "adminPw", "adminRO", "ownerPw", "ownerRW", "ownerRO", "peerR", "peerW"}, nil, nil},
		{"re-scope unowned (admin∧manage only)", http.MethodPatch, "/api/v1/cluster/namespaces/unowned", `{"scope":{"k":"v"}}`,
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		{"find by name (read)", http.MethodGet, "/api/v1/cluster/namespaces?q=bobs", "",
			[]string{"op", "adminPw", "adminRO", "ownerPw", "ownerRW", "ownerRO", "peer", "peerR", "peerW", "mgrNoAdm", "foreign"}, nil, nil},
		// The record route answers what a TICKET would, exactly as the two
		// searches do (D-A10, extended to this route by a review): a seat with no grant on a namespace another member
		// owns no longer reads its display name, scope and placement here
		// — `peer` and `mgrNoAdm` are refused, while `peerR`/`peerW`, who
		// hold grants, still pass. Reads through three doors must agree,
		// or the widest door is the only one that matters.
		{"namespace record bobs (scope wall + D-A10)", http.MethodGet, "/api/v1/cluster/namespaces/bobs", "",
			[]string{"op", "adminPw", "adminRO", "ownerPw", "ownerRW", "ownerRO", "peerR", "peerW"}, nil, nil},
		{"read ticket bobs", http.MethodGet, "/auth/ticket?ns=bobs&verbs=read", "",
			[]string{"adminPw", "adminRO", "ownerPw", "ownerRW", "ownerRO", "peerR", "peerW"}, []string{"op"}, nil},
		{"write ticket bobs", http.MethodGet, "/auth/ticket?ns=bobs&verbs=write", "",
			[]string{"adminPw", "ownerPw", "ownerRW", "peerW"}, []string{"op"}, nil},
		// ── sharing ──
		{"grant read on bobs → carol", http.MethodPost, "/api/v1/tenant/grants", `{"username":"carol","namespace":"bobs","access":"read"}`,
			[]string{"op", "adminPw", "adminMg", "ownerPw"}, nil, nil},
		{"grant write on bobs → carol", http.MethodPost, "/api/v1/tenant/grants", `{"username":"carol","namespace":"bobs","access":"write"}`,
			[]string{"op", "adminPw", "adminMg", "ownerPw"}, nil, nil},
		{"grant on unowned → carol", http.MethodPost, "/api/v1/tenant/grants", `{"username":"carol","namespace":"unowned","access":"read"}`,
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		{"grant bobs → mallory (not seated here)", http.MethodPost, "/api/v1/tenant/grants", `{"username":"mallory","namespace":"bobs","access":"read"}`,
			nil, nil, nil},
		{"list grants", http.MethodGet, "/api/v1/tenant/grants", "",
			[]string{"op", "adminPw", "adminMg", "ownerPw", "ownerOwn", "peer", "peerR", "peerW", "mgrNoAdm", "foreign"}, nil, nil},
		{"revoke carol on bobs", http.MethodDelete, "/api/v1/tenant/grants?username=carol&namespace=bobs", "",
			[]string{"op", "adminPw", "adminMg", "ownerPw"}, []string{"ownerOwn"},
			func() {
				must(call(t, ts, http.MethodPost, "/api/v1/tenant/grants", ownerPw, `{"username":"carol","namespace":"bobs","access":"read"}`), "re-grant carol")
			}},
		// ── the tenant plane ──
		// Listing members: every seat of the
		// tenant holding read lists ITS OWN tenant's members (a non-admin
		// gets the directory view: username, names, email, kind, sponsor,
		// role); an admin with manage keeps the full rows. foreign passes
		// because it lists OTHER, never acme (TestMemberListingStaysInTenant
		// checks the bodies); ownerOwn holds no read.
		{"list members", http.MethodGet, "/api/v1/tenant/members", "",
			[]string{"op", "adminPw", "adminRO", "adminMg", "ownerPw", "ownerRW", "ownerRO", "peer", "peerR", "peerW", "mgrNoAdm", "foreign"}, nil, nil},
		{"seat a member", http.MethodPost, "/api/v1/tenant/members", `{"username":"zed","password":"z"}`,
			[]string{"op", "adminPw", "adminMg", "foreign"}, nil, nil},
		{"make carol admin", http.MethodPatch, "/api/v1/tenant/members/carol", `{"is_admin":false}`,
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		{"mint enrollment token [read] for tina (admin∧manage, ≤ own caps)", http.MethodPost, "/api/v1/tenant/enroll-tokens", `{"username":"tina","caps":["read"]}`,
			[]string{"op", "adminPw"}, nil, nil},
		{"mint enrollment token [manage] for tina (adminMg holds manage)", http.MethodPost, "/api/v1/tenant/enroll-tokens", `{"username":"tina","caps":["manage"]}`,
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		// ── invitations: enrollment bound to a policy (handoff 2026-09-07) ──
		// foreign is an admin of ITS OWN tenant, so it mints there — the
		// tenant wall, not the route, is what keeps acme's out of reach.
		{"mint invitation [read] (admin∧manage, ≤ own caps)", http.MethodPost, "/api/v1/tenant/invitations", `{"kind":"agent","caps":["read"]}`,
			[]string{"op", "adminPw", "foreign"}, nil, nil},
		{"mint invitation [manage] (adminMg holds manage)", http.MethodPost, "/api/v1/tenant/invitations", `{"kind":"agent","caps":["manage"]}`,
			[]string{"op", "adminPw", "adminMg", "foreign"}, nil, nil},
		{"list invitations (admin∧manage)", http.MethodGet, "/api/v1/tenant/invitations", "",
			[]string{"op", "adminPw", "adminMg", "foreign"}, nil, nil},
		// A passphrase (§1a) changes what the TOKEN demands, never who may
		// mint it: the same seat ∧ cap, protected or not.
		{"mint invitation with a passphrase", http.MethodPost, "/api/v1/tenant/invitations", `{"kind":"agent","caps":["manage"],"generate_passphrase":true}`,
			[]string{"op", "adminPw", "adminMg", "foreign"}, nil, nil},
		{"mint enrollment token with a passphrase for tina", http.MethodPost, "/api/v1/tenant/enroll-tokens", `{"username":"tina","caps":["manage"],"generate_passphrase":true}`,
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		{"revoke an unknown invitation (nobody: 404 even for admins)", http.MethodDelete, "/api/v1/tenant/invitations/v-nope", "",
			nil, nil, nil},
		{"mint MY api key [read] (own)", http.MethodPost, "/api/v1/tenant/authenticators", `{"kind":"api_key","label":"x","caps":["read"]}`,
			[]string{"adminPw", "ownerPw", "peer", "peerR", "peerW", "mgrNoAdm", "foreign"}, []string{"op"}, nil},
		{"mint MY api key [manage] (only holders of manage)", http.MethodPost, "/api/v1/tenant/authenticators", `{"kind":"api_key","label":"x","caps":["manage"]}`,
			[]string{"adminPw", "adminMg", "mgrNoAdm", "foreign"}, []string{"op"}, nil},
		{"mint tina an api key [read] (admin∧manage, ≤ own caps)", http.MethodPost, "/api/v1/tenant/authenticators", `{"username":"tina","kind":"api_key","label":"x","caps":["read"]}`,
			[]string{"op", "adminPw"}, nil, nil},
		{"mint tina an api key [manage]", http.MethodPost, "/api/v1/tenant/authenticators", `{"username":"tina","kind":"api_key","label":"x","caps":["manage"]}`,
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		{"list tina's credentials (admin∧manage)", http.MethodGet, "/api/v1/tenant/authenticators?username=tina", "",
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		{"list MY credentials (own)", http.MethodGet, "/api/v1/tenant/authenticators", "",
			[]string{"adminPw", "adminMg", "ownerPw", "ownerOwn", "peer", "peerR", "peerW", "mgrNoAdm", "foreign"}, []string{"op"}, nil},
		// verify (proposed extension, identity/verify-route): admin∧manage
		// or the operator, never an ordinary member (own included) and
		// never an application confined to a tenant it did not create —
		// appAll/appRead hold tenant.read but never created acme, so D-A3
		// refuses them here exactly as it does everywhere else on this
		// tenant. The signature is 64 zero bytes: a well-formed ed25519
		// signature that verifies under nothing, so each passing actor
		// reaches the route's own answer (200 {"valid":false} — bob holds
		// no public key) rather than the 400 a malformed one would earn
		// before any of this is decided.
		{"verify a signature against bob (admin∧manage)", http.MethodPost, "/api/v1/tenant/authenticators/verify",
			fmt.Sprintf(`{"username":"bob","message":"aGVsbG8=","signature":%q}`,
				base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))),
			[]string{"op", "adminPw", "adminMg"}, nil, nil},
		// ── RFC-0031 person invitations: an admin seat ∧ manage, in the
		// token's OWN tenant (foreign mints and lists in its own, never
		// acme's — the per-id revoke below proves the wall), the operator
		// naming the tenant; never an application, a member, or a narrowed
		// key. ──
		{"list person invitations", http.MethodGet, "/api/v1/tenant/person-invitations", "",
			[]string{"op", "adminPw", "adminMg", "foreign"}, nil, nil},
		{"mint a person invitation", http.MethodPost, "/api/v1/tenant/person-invitations", `{"email":"x@example.test"}`,
			[]string{"op", "adminPw", "adminMg", "foreign"}, nil, nil},
		// ── RFC-0031 account routes: ONLY the provider's id_token, which
		// no actor here holds (the harness trusts no issuer). An acting
		// token, an api key's token, the cluster token, an application's
		// token, junk and nothing are all the same 401. ──
		{"read the account", http.MethodGet, "/api/v1/account", "", nil, nil, nil},
		{"ensure the account", http.MethodPost, "/api/v1/account", "", nil, nil, nil},
		{"create a tenant as an account", http.MethodPost, "/api/v1/account/tenants", `{"display_name":"x"}`, nil, nil, nil},
		{"redeem a person invitation", http.MethodPost, "/api/v1/account/invitations/redeem", `{"token":"pi_x"}`, nil, nil, nil},
		{"leave a tenant as an account", http.MethodDelete, "/api/v1/account/tenants/acme", "", nil, nil, nil},
		// ── the namespace trash (trash.go). Restore runs delete's own rule
		// (owner∧own, admin∧manage, the operator); purge now is admin∧manage
		// or the operator only; the trash listing is read inside the tenant
		// wall; the retention is set by the operator alone and read by
		// tenant admins. Each mutating row re-arms its namespace first. ──
		{"restore trash-ns (delete's rule)", http.MethodPost, "/api/v1/cluster/namespaces/trash-ns/restore", "",
			[]string{"op", "adminPw", "adminMg", "ownerPw", "ownerOwn"}, nil,
			func() { opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/trash-ns", "") }},
		{"purge now purge-ns (admin∧manage)", http.MethodPost, "/api/v1/cluster/namespaces/purge-ns/purge", `{"confirm":"purge-ns"}`,
			[]string{"op", "adminPw", "adminMg"}, nil,
			func() {
				call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", ownerPw, `{"namespace":"purge-ns"}`)
				opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/purge-ns", "")
			}},
		{"list the trash (read)", http.MethodGet, "/api/v1/cluster/namespaces?deleted=true", "",
			[]string{"op", "adminPw", "adminRO", "ownerPw", "ownerRW", "ownerRO", "peer", "peerR", "peerW", "mgrNoAdm", "foreign"}, nil, nil},
		{"read tenant settings (admin∧read)", http.MethodGet, "/api/v1/tenant/settings", "",
			[]string{"op", "adminPw", "adminRO", "foreign"}, nil, nil},
		{"set namespace retention (operator only)", http.MethodPut, "/api/v1/cluster/tenants/acme/settings", `{"namespace_retention_days":30}`,
			[]string{"op"}, nil, nil},
		{"application trash list (none created acme's)", http.MethodGet, "/api/v1/tenant/namespaces?deleted=true", "",
			nil, nil, nil},
		{"application restore (none created acme's)", http.MethodPost, "/api/v1/tenant/namespaces/trash-ns/restore", "",
			nil, nil,
			func() { opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/trash-ns", "") }},
		// ── cordon + delete last: they change what later rows would see ──
		{"cordon cordon-ns", http.MethodPost, "/api/v1/cluster/namespaces/cordon-ns/cordon", "",
			[]string{"op", "adminPw", "adminMg", "ownerPw", "ownerOwn"}, nil, nil},
	}

	refused := func(code int) bool { return code == 401 || code == 403 || code == 404 }
	for _, rw := range rows {
		for _, a := range actors {
			if contains(rw.skip, a.name) {
				continue
			}

			if rw.before != nil {
				rw.before()
			}

			resp := send(a.tok, rw.method, rw.path, rw.body)
			want := contains(rw.pass, a.name)
			got := !refused(resp.StatusCode)
			if got != want {
				verdict := "HOLE (accepted, must refuse)"
				if want {
					verdict = "over-reach (refused, must pass)"
				}

				t.Errorf("%-52s %-9s → %d  %s", rw.name, a.name, resp.StatusCode, verdict)
			}
		}
	}

	// RFC-0031: revoking one of acme's person invitations by id. Each
	// actor gets a fresh invitation; only acme's admins (and the operator
	// naming acme) revoke it — foreign, an admin of OTHER, gets the same
	// 404 an unknown id gets.
	for _, a := range actors {
		resp := call(t, ts, http.MethodPost, "/api/v1/tenant/person-invitations", adminPw, `{}`)
		var minted struct {
			Invitation struct {
				ID string `json:"id"`
			} `json:"invitation"`
		}
		decode(t, resp, &minted)
		got := send(a.tok, http.MethodDelete, "/api/v1/tenant/person-invitations/"+minted.Invitation.ID, "")
		want := contains([]string{"op", "adminPw", "adminMg"}, a.name)
		if !refused(got.StatusCode) != want {
			t.Errorf("revoke acme's person invitation by %s → %d (want pass=%v)", a.name, got.StatusCode, want)
		}

		if a.name == "foreign" && got.StatusCode != http.StatusNotFound {
			t.Errorf("foreign's cross-tenant revoke answered %d, want the uniform 404", got.StatusCode)
		}
	}

	// Escalation: a narrowed key may not mint a wider one for its own identity.
	for _, tc := range []struct{ who, tok, cap string }{{"ownerOwn", ownerOwn, "read"}, {"ownerOwn", ownerOwn, "write"}, {"ownerOwn", ownerOwn, "manage"}, {"ownerPw", ownerPw, "manage"}, {"adminRO", adminRO, "write"}} {
		resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", tc.tok, `{"kind":"api_key","label":"esc","caps":["`+tc.cap+`"]}`)
		wantOK := false // neither an own-only key nor a member's password (read,write,own) holds these
		if (resp.StatusCode == http.StatusOK) != wantOK {
			t.Errorf("escalation: %s minting [%s] → %d", tc.who, tc.cap, resp.StatusCode)
		}
	}

	// An admin's enrollment token may not bind caps the admin's credential lacks.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", adminMg, `{"username":"carol","caps":["read","write"]}`); resp.StatusCode != http.StatusForbidden {
		t.Errorf("adminMg minted an enrollment token with read,write it does not hold: %d", resp.StatusCode)
	}

	// The same bound on an invitation: the policy's caps are ⊆ the minter's.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/invitations", adminMg, `{"kind":"agent","caps":["read","write"]}`); resp.StatusCode != http.StatusForbidden {
		t.Errorf("adminMg minted an invitation with read,write it does not hold: %d", resp.StatusCode)
	}

	// An invitation minted in acme is invisible (and unrevocable) to other.
	minted := call(t, ts, http.MethodPost, "/api/v1/tenant/invitations", adminPw, `{"kind":"agent","name_prefix":"cross","caps":["read"]}`)
	must(minted, "cross-tenant invitation")
	var crossInv struct {
		Invitation struct {
			ID string `json:"id"`
		} `json:"invitation"`
	}
	decode(t, minted, &crossInv)
	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/invitations/"+crossInv.Invitation.ID, foreign, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("foreign admin revoked acme's invitation: %d", resp.StatusCode)
	}

	var foreignList struct {
		Invitations []map[string]any `json:"invitations"`
	}
	decode(t, call(t, ts, http.MethodGet, "/api/v1/tenant/invitations", foreign, ""), &foreignList)
	for _, v := range foreignList.Invitations {
		if v["id"] == crossInv.Invitation.ID {
			t.Errorf("foreign admin listed acme's invitation: %v", v)
		}
	}

	// An invitation never mints a person: people sign in.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/invitations", adminPw, `{"kind":"person","caps":["read"]}`); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("invitation of kind person accepted: %d", resp.StatusCode)
	}

	// A passphrase is either typed or generated, never both.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/invitations", adminPw,
		`{"kind":"agent","caps":["read"],"passphrase":"x","generate_passphrase":true}`); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("both a typed and a generated passphrase accepted: %d", resp.StatusCode)
	}

	// Foreign never sees acme's namespaces by name; acme's search never leaks other's.
	resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?q=bobs", foreign, "")
	var found struct {
		Count int `json:"count"`
	}
	decode(t, resp, &found)
	if found.Count != 0 {
		t.Errorf("foreign tenant found acme's namespace by name: %d", found.Count)
	}

	// Owner listing shows only what bob owns; peers see nothing; admin sees all.
	resp = call(t, ts, http.MethodGet, "/api/v1/tenant/grants", peer, "")
	var listed struct {
		Grants []map[string]any `json:"grants"`
	}
	decode(t, resp, &listed)
	if len(listed.Grants) != 0 {
		t.Errorf("peer lists grants it does not own: %v", listed.Grants)
	}

	// Delete: owner with own, admin with manage; never a peer, a narrowed key, or a foreigner.
	for _, a := range []struct{ name, tok string }{{"ownerRW", ownerRW}, {"peerW", peerW}, {"mgrNoAdm", mgrNoAdm}, {"foreign", foreign}, {"adminRO", adminRO}, {"none", ""}} {
		if resp := send(a.tok, http.MethodDelete, "/api/v1/cluster/namespaces/del-ns", ""); !refused(resp.StatusCode) {
			t.Errorf("delete del-ns by %s → %d HOLE", a.name, resp.StatusCode)
		}
	}

	if resp := send(ownerOwn, http.MethodDelete, "/api/v1/cluster/namespaces/del-ns", ""); refused(resp.StatusCode) {
		t.Errorf("delete del-ns by ownerOwn → %d over-reach", resp.StatusCode)
	}

	if resp := send(adminMg, http.MethodDelete, "/api/v1/cluster/namespaces/del-ns-op", ""); refused(resp.StatusCode) {
		t.Errorf("delete del-ns-op by adminMg → %d over-reach", resp.StatusCode)
	}

	// Applications (RFC-0019): positive confirmation that a properly
	// scoped one still WORKS on its own tenant, matching the negative
	// space the matrix above just proved on acme/other/bobs.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=app-foreign-own", appForeign, `{"username":"m1","password":""}`); resp.StatusCode != http.StatusOK {
		t.Errorf("appForeign could not seat a member in its OWN tenant: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodGet, "/api/v1/cluster/tenants", appAll, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("appAll could not list its own tenants: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", appRead,
		`{"slug":"app-read-should-fail","display_name":"x","admin":{"username":"x","password":""}}`); resp.StatusCode != http.StatusForbidden {
		t.Errorf("appRead (no tenant.create) created a tenant: %d, want 403", resp.StatusCode)
	}

	// F1 (RFC-0019 review): an application may never act on an identity it
	// did not create, even inside a tenant it owns outright — alice exists
	// (created by the operator when acme was set up), so appForeign may
	// neither seat her as admin of its own tenant nor mint her anything.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=app-foreign-own", appForeign,
		`{"username":"alice","is_admin":true,"password":""}`); resp.StatusCode != http.StatusForbidden {
		t.Errorf("appForeign seated alice (an identity it did not create) as admin: %d, want 403", resp.StatusCode)
	}

	enroll := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=app-foreign-own", appForeign,
		`{"username":"alice","caps":["manage"]}`)
	absent := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=app-foreign-own", appForeign,
		`{"username":"no-such-person","caps":["manage"]}`)
	if enroll.StatusCode != http.StatusNotFound || absent.StatusCode != http.StatusNotFound || bodyOf(t, enroll) != bodyOf(t, absent) {
		t.Errorf("enrollment onto an identity this application did not create = %d %s, absent = %d %s",
			enroll.StatusCode, bodyOf(t, enroll), absent.StatusCode, bodyOf(t, absent))
	}
}

func quoteAll(ss []string) string {
	q := make([]string, 0, len(ss))
	for _, s := range ss {
		q = append(q, fmt.Sprintf("%q", s))
	}

	return strings.Join(q, ",")
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}

	return false
}

var _ = httptest.NewServer

// accessCase is one cell of the grant matrix. verbs and kinds are the
// ticket answer. noKinds means the ticket has no kinds field. has and
// lacks name namespaces in a list answer.
type accessCase struct {
	name, who, method, path, body string
	status                        int
	text                          string
	verbs                         []string
	kinds                         []string
	noKinds                       bool
	has, lacks                    []string
	once                          []string
}

// TestGrantAccessMatrix is the RFC-0039 permission matrix. It extends
// this file. It does not replace TestPermissionMatrix. Team routes and
// rule 8 are step 2, so this table records today's answer for a direct
// grant over a team grant. A read sponsor sees the live record. In the
// trash that seat gets 404. An own sponsor still sees the trashed record.
func TestGrantAccessMatrix(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("setup %s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`), "acme")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","display_name":"Other","admin":{"username":"mallory","password":"m"}}`), "other")
	admin, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	foreign, _ := exchange(t, ts, `{"username":"mallory","password":"m"}`, http.StatusOK)

	people := []string{"ana", "ben", "cy", "dee", "eve", "fay", "gil", "own", "nix", "stale", "overlay", "more", "trasher", "peek", "spon-read", "spon-own", "spon-trash", "spon-read-trash", "gone-r", "child-r", "child-o", "old", "mgr"}
	for _, u := range people {
		must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"`+u+`","password":"`+u+`"}`), "seat "+u)
	}

	for _, seat := range []struct{ user, kind string }{{"ana-bot", "agent"}, {"ben-bot", "agent"}, {"pipe", "service"}} {
		must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"`+seat.user+`","kind":"`+seat.kind+`"}`), seat.user)
	}

	key := func(username string, caps ...string) string {
		t.Helper()
		body := fmt.Sprintf(`{"username":%q,"kind":"api_key","label":"k","caps":[%s]}`, username, quoteAll(caps))
		resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", admin, body)
		must(resp, "key "+username)
		var out struct {
			Key string `json:"key"`
		}
		decode(t, resp, &out)
		tok, _ := exchange(t, ts, `{"api_key":"`+out.Key+`"}`, http.StatusOK)
		return tok
	}

	tok := map[string]string{}
	for _, u := range people {
		tok[u], _ = exchange(t, ts, `{"username":"`+u+`","password":"`+u+`"}`, http.StatusOK)
	}

	tok["alice"] = admin
	tok["mallory"] = foreign
	tok["adminMg"] = key("alice", "manage")
	tok["adminRO"] = key("alice", "read")
	tok["mgrKey"] = key("mgr", "read", "write", "manage")
	tok["ana-bot"] = key("ana-bot", "read", "write")
	tok["ben-bot"] = key("ben-bot", "read", "write")
	tok["pipe"] = key("pipe", "read", "write")

	pin := func(who, ns string) {
		t.Helper()
		must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", tok[who], `{"namespace":"`+ns+`","display_name":"`+ns+`"}`), ns)
	}

	pin("own", "orders")
	pin("trasher", "gone")
	pin("gone-r", "goner")
	pin("child-r", "childr")
	pin("child-o", "childo")
	pin("ana-bot", "botns")
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", foreign, `{"namespace":"theirs","display_name":"theirs"}`), "theirs")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"ops-log","display_name":"ops-log","scope":{"tenant":"acme"}}`), "ops-log")

	rules := `{"everyone":["post.comment"],"by_grant":["post.decision"]}`
	for _, ns := range []string{"orders", "ops-log", "childo"} {
		must(call(t, ts, http.MethodPut, "/api/v1/cluster/namespaces/"+ns+"/allowed-kinds", admin, rules), "rules "+ns)
	}

	grant := func(body string) {
		t.Helper()
		must(call(t, ts, http.MethodPost, "/api/v1/tenant/grants", admin, body), body)
	}

	grant(`{"username":"cy","namespace":"orders","access":"read"}`)
	grant(`{"username":"dee","namespace":"orders","access":"write","kinds":[]}`)
	grant(`{"username":"eve","namespace":"orders","access":"write","kinds":["post.decision"]}`)
	grant(`{"username":"more","namespace":"orders","access":"write","kinds":["post.decision","post.extra"]}`)
	grant(`{"username":"peek","namespace":"gone","access":"read"}`)
	grant(`{"username":"old","namespace":"orders","access":"read"}`)

	acme := ids.tenants["acme"].ID
	idOf := func(user string) string {
		t.Helper()
		m, ok := ids.seatByUsername(user)
		if !ok {
			t.Fatalf("no seat %s", user)
		}

		return m.ID
	}

	reviewers := ids.addTeam(acme, "reviewers", idOf("ana"), idOf("alice"), idOf("cy"), idOf("dee"), idOf("overlay"), idOf("nix"), idOf("more"))
	ids.grantTeam(reviewers, "orders", cluster.GrantWrite, []string{"post.decision"}, 0)
	ids.grantTeam(reviewers, "theirs", cluster.GrantWrite, []string{"post.decision"}, 0)
	writers := ids.addTeam(acme, "writers", idOf("ben"), idOf("ben-bot"))
	ids.grantTeam(writers, "orders", cluster.GrantWrite, nil, 0)
	readers := ids.addTeam(acme, "readers", idOf("ana"), idOf("own"))
	ids.grantTeam(readers, "orders", cluster.GrantRead, []string{"post.decision"}, 0)
	ops := ids.addTeam(acme, "ops", idOf("gil"))
	ids.grantTeam(ops, "ops-log", cluster.GrantWrite, []string{"post.decision"}, 0)
	oldpin := ids.addTeam(acme, "oldpin", idOf("stale"))
	ids.grantTeam(oldpin, "orders", cluster.GrantWrite, []string{"post.decision"}, 1)
	ids.grants[idOf("nix")+"|orders"] = cluster.GrantNone

	ids.sponsorSeat(idOf("ana-bot"), idOf("ana"), "own")
	ids.sponsorSeat(idOf("child-r"), idOf("spon-read"), "read")
	ids.sponsorSeat(idOf("child-o"), idOf("spon-own"), "own")
	ids.sponsorSeat(idOf("trasher"), idOf("spon-trash"), "own")
	ids.sponsorSeat(idOf("gone-r"), idOf("spon-read-trash"), "read")

	priv, tenant, target := actAsFixture(t, ts, "desk", "tenant.read")
	_, appTok, _ := exchangeApplication(t, ts, "desk", priv, http.StatusOK)
	tok["app"] = appTok
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant="+tenant, appTok, `{"namespace":"desk-ns","display_name":"desk-ns"}`), "desk-ns")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant="+tenant, appTok, `{"username":"desk-peer","password":"peer"}`), "desk-peer")
	// A password does not sign in to a tenant an application manages.
	// The application acts as the seat.
	tok["desk-peer"], _ = exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":"desk-peer"}`, assertion.Sign(priv, "desk", time.Now()), tenant), http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant="+tenant, appTok, `{"username":"`+target+`","namespace":"desk-ns","access":"write"}`), "grant target")
	ids.scopes.allowedKinds["desk-ns"] = cluster.AllowedKinds{Everyone: []string{"post.comment"}, ByGrant: []string{"post.decision"}}
	ids.grantKinds[idOf(target)+"|desk-ns"] = []string{"post.decision"}
	signed := assertion.Sign(priv, "desk", time.Now())
	tok["acting"], _ = exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target), http.StatusOK)

	wCluster := seatClusterService(t, ts, "w-cluster-seat", []string{"read", "write"})
	_, tok["cluster"], _ = exchangeApplication(t, ts, "w-cluster-seat", wCluster, http.StatusOK)

	if ok, err := ids.RetireMembership(context.Background(), acme, "old"); err != nil || !ok {
		t.Fatalf("retire old: %v", err)
	}

	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/gone", ""), "trash gone")
	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/goner", ""), "trash goner")

	both := []string{"post.comment", "post.decision"}
	everyone := []string{"post.comment"}
	readOnly := "namespace is owned by another member (no grant covers read)"
	writeOnly := "namespace is owned by another member (no grant covers write)"
	shared := "this namespace is shared by grant (no grant covers read)"
	otherTenant := "namespace not pinned"
	clusterSeat := "a cluster seat is not a tenant"
	scopeAcme := "/api/v1/cluster/namespaces?scope=" + url.QueryEscape(`{"tenant":"acme"}`)

	rows := []accessCase{
		// Examples 1 to 11, on orders unless the name says otherwise.
		{"example 1 ana read", "ana", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusOK, "", []string{"read"}, nil, true, nil, nil, nil},
		{"example 1 ana write kinds", "ana", http.MethodGet, "/auth/ticket?ns=orders&verbs=write", "", http.StatusOK, "", []string{"write"}, both, false, nil, nil, nil},
		{"example 2 ben write kinds are everyone", "ben", http.MethodGet, "/auth/ticket?ns=orders&verbs=write", "", http.StatusOK, "", []string{"write"}, everyone, false, nil, nil, nil},
		{"example 3 cy read", "cy", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusOK, "", []string{"read"}, nil, true, nil, nil, nil},
		{"example 3 cy write refused", "cy", http.MethodGet, "/auth/ticket?ns=orders&verbs=write", "", http.StatusForbidden, writeOnly, nil, nil, false, nil, nil, nil},
		{"example 4 dee write loses the team kinds", "dee", http.MethodGet, "/auth/ticket?ns=orders&verbs=write", "", http.StatusOK, "", []string{"write"}, everyone, false, nil, nil, nil},
		{"example 5 eve write", "eve", http.MethodGet, "/auth/ticket?ns=orders&verbs=write", "", http.StatusOK, "", []string{"write"}, both, false, nil, nil, nil},
		{"example 6 fay read refused", "fay", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusForbidden, readOnly, nil, nil, false, nil, nil, nil},
		{"example 7 ana-bot does not inherit ana", "ana-bot", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusForbidden, readOnly, nil, nil, false, nil, nil, nil},
		{"example 7 ana reads the bot namespace", "ana", http.MethodGet, "/auth/ticket?ns=botns&verbs=read", "", http.StatusOK, "", []string{"read"}, nil, true, nil, nil, nil},
		{"example 8 ben-bot write", "ben-bot", http.MethodGet, "/auth/ticket?ns=orders&verbs=write", "", http.StatusOK, "", []string{"write"}, everyone, false, nil, nil, nil},
		{"example 9 admin kinds come from the team", "alice", http.MethodGet, "/auth/ticket?ns=orders&verbs=write", "", http.StatusOK, "", []string{"write"}, both, false, nil, nil, nil},
		{"example 10 owner write kinds are everyone", "own", http.MethodGet, "/auth/ticket?ns=orders&verbs=write", "", http.StatusOK, "", []string{"write"}, everyone, false, nil, nil, nil},
		{"example 10 owner read has no kinds", "own", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusOK, "", []string{"read"}, nil, true, nil, nil, nil},
		{"example 11 gil on the operator pin", "gil", http.MethodGet, "/auth/ticket?ns=ops-log&verbs=write", "", http.StatusOK, "", []string{"write"}, both, false, nil, nil, nil},
		{"example 11 fay needs no grant on the operator pin", "fay", http.MethodGet, "/auth/ticket?ns=ops-log&verbs=write", "", http.StatusOK, "", []string{"write"}, everyone, false, nil, nil, nil},

		// The same resolver, the seats the examples do not name.
		{"direct none hides the team", "nix", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusForbidden, readOnly, nil, nil, false, nil, nil, nil},
		{"stale incarnation gives nothing", "stale", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusForbidden, readOnly, nil, nil, false, nil, nil, nil},
		{"a direct grant with an extra kind still filters", "more", http.MethodGet, "/auth/ticket?ns=orders&verbs=write", "", http.StatusOK, "", []string{"write"}, both, false, nil, nil, nil},
		{"manage is not access", "mgrKey", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusForbidden, readOnly, nil, nil, false, nil, nil, nil},
		{"a service with no grant", "pipe", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusForbidden, readOnly, nil, nil, false, nil, nil, nil},
		{"I-1 other tenant", "mallory", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusNotFound, otherTenant, nil, nil, false, nil, nil, nil},
		{"a team grant on another tenant pin", "ana", http.MethodGet, "/auth/ticket?ns=theirs&verbs=read", "", http.StatusNotFound, otherTenant, nil, nil, false, nil, nil, nil},
		{"admin without read", "adminMg", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusForbidden, "lacks the read capability", nil, nil, false, nil, nil, nil},
		{"admin without manage still reads", "adminRO", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusOK, "", []string{"read"}, nil, true, nil, nil, nil},
		{"admin without write", "adminRO", http.MethodGet, "/auth/ticket?ns=orders&verbs=write", "", http.StatusForbidden, "lacks the write capability", nil, nil, false, nil, nil, nil},
		{"operator has no acting token", "OP", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusUnauthorized, "acting token required", nil, nil, false, nil, nil, nil},
		{"application key is not a tenant", "app", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusForbidden, clusterSeat, nil, nil, false, nil, nil, nil},
		{"cluster service is not a tenant", "cluster", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusForbidden, clusterSeat, nil, nil, false, nil, nil, nil},
		{"application key on its own namespace", "app", http.MethodGet, "/auth/ticket?ns=desk-ns&verbs=read", "", http.StatusForbidden, clusterSeat, nil, nil, false, nil, nil, nil},
		{"application-created namespace, no grant", "desk-peer", http.MethodGet, "/auth/ticket?ns=desk-ns&verbs=read", "", http.StatusForbidden, shared, nil, nil, false, nil, nil, nil},
		{"act_as uses the target grant", "acting", http.MethodGet, "/auth/ticket?ns=desk-ns&verbs=write", "", http.StatusOK, "", []string{"write"}, both, false, nil, nil, nil},
		{"a removed seat holds nothing", "old", http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusForbidden, "seat_retired", nil, nil, false, nil, nil, nil},

		// Sponsorship. A read sponsor sees the live record. An own sponsor does too.
		{"I-6 read sponsor ticket", "spon-read", http.MethodGet, "/auth/ticket?ns=childr&verbs=read", "", http.StatusOK, "", []string{"read"}, nil, true, nil, nil, nil},
		{"I-6 read sponsor write refused", "spon-read", http.MethodGet, "/auth/ticket?ns=childr&verbs=write", "", http.StatusForbidden, writeOnly, nil, nil, false, nil, nil, nil},
		{"I-6 read sponsor record", "spon-read", http.MethodGet, "/api/v1/cluster/namespaces/childr", "", http.StatusOK, "childr", nil, nil, false, nil, nil, nil},
		{"own sponsor read", "spon-own", http.MethodGet, "/auth/ticket?ns=childo&verbs=read", "", http.StatusOK, "", []string{"read"}, nil, true, nil, nil, nil},
		{"own sponsor write kinds are everyone", "spon-own", http.MethodGet, "/auth/ticket?ns=childo&verbs=write", "", http.StatusOK, "", []string{"write"}, everyone, false, nil, nil, nil},
		{"own sponsor record", "spon-own", http.MethodGet, "/api/v1/cluster/namespaces/childo", "", http.StatusOK, "childo", nil, nil, false, nil, nil, nil},

		// Record, columns, and index detail use one wall.
		{"ana record", "ana", http.MethodGet, "/api/v1/cluster/namespaces/orders", "", http.StatusOK, "orders", nil, nil, false, nil, nil, nil},
		{"fay record", "fay", http.MethodGet, "/api/v1/cluster/namespaces/orders", "", http.StatusNotFound, "namespace not pinned", nil, nil, false, nil, nil, nil},
		{"nix record", "nix", http.MethodGet, "/api/v1/cluster/namespaces/orders", "", http.StatusNotFound, "namespace not pinned", nil, nil, false, nil, nil, nil},
		{"ana columns", "ana", http.MethodGet, "/api/v1/cluster/namespaces/orders/columns", "", 0, "", nil, nil, false, nil, nil, nil},
		{"fay columns", "fay", http.MethodGet, "/api/v1/cluster/namespaces/orders/columns", "", http.StatusNotFound, "namespace not pinned", nil, nil, false, nil, nil, nil},
		{"ana index detail", "ana", http.MethodGet, "/api/v1/cluster/namespaces/orders/indexes", "", 0, "", nil, nil, false, nil, nil, nil},
		{"fay index detail", "fay", http.MethodGet, "/api/v1/cluster/namespaces/orders/indexes", "", http.StatusNotFound, "namespace not pinned", nil, nil, false, nil, nil, nil},

		// Trash. A grantee sees nothing. A read sponsor sees nothing.
		// The owner, the own sponsor, and an admin read.
		{"owner read of a deleted namespace", "trasher", http.MethodGet, "/auth/ticket?ns=gone&verbs=read", "", http.StatusOK, "", []string{"read"}, nil, true, nil, nil, nil},
		{"owner write of a deleted namespace", "trasher", http.MethodGet, "/auth/ticket?ns=gone&verbs=write", "", http.StatusLocked, "namespace is deleted", nil, nil, false, nil, nil, nil},
		{"grantee of a deleted namespace", "peek", http.MethodGet, "/auth/ticket?ns=gone&verbs=read", "", http.StatusNotFound, "namespace not pinned", nil, nil, false, nil, nil, nil},
		{"admin read of a deleted namespace", "alice", http.MethodGet, "/auth/ticket?ns=gone&verbs=read", "", http.StatusOK, "", []string{"read"}, nil, true, nil, nil, nil},
		{"own sponsor read of a deleted namespace", "spon-trash", http.MethodGet, "/auth/ticket?ns=gone&verbs=read", "", http.StatusOK, "", []string{"read"}, nil, true, nil, nil, nil},
		{"deleted record hidden from a grantee", "peek", http.MethodGet, "/api/v1/cluster/namespaces/gone", "", http.StatusNotFound, "namespace not pinned", nil, nil, false, nil, nil, nil},
		{"read sponsor ticket of a deleted namespace", "spon-read-trash", http.MethodGet, "/auth/ticket?ns=goner&verbs=read", "", http.StatusNotFound, "namespace not pinned", nil, nil, false, nil, nil, nil},
		{"deleted record hidden from a read sponsor", "spon-read-trash", http.MethodGet, "/api/v1/cluster/namespaces/goner", "", http.StatusNotFound, "namespace not pinned", nil, nil, false, nil, nil, nil},
		{"deleted record open to the owner", "trasher", http.MethodGet, "/api/v1/cluster/namespaces/gone", "", http.StatusOK, "gone", nil, nil, false, nil, nil, nil},

		// Listings. Two teams are one row. A read sponsor is listed.
		{"ana lists orders by name", "ana", http.MethodGet, "/api/v1/cluster/namespaces?q=orders", "", http.StatusOK, "", nil, nil, false, []string{"orders"}, nil, []string{"orders"}},
		{"fay does not list orders", "fay", http.MethodGet, "/api/v1/cluster/namespaces?q=orders", "", http.StatusOK, "", nil, nil, false, nil, []string{"orders"}, nil},
		{"fay lists the operator pin", "fay", http.MethodGet, "/api/v1/cluster/namespaces?q=ops-log", "", http.StatusOK, "", nil, nil, false, []string{"ops-log"}, nil, nil},
		{"nix does not list orders", "nix", http.MethodGet, "/api/v1/cluster/namespaces?q=orders", "", http.StatusOK, "", nil, nil, false, nil, []string{"orders"}, nil},
		{"ana lists by scope", "ana", http.MethodGet, scopeAcme, "", http.StatusOK, "", nil, nil, false, []string{"orders", "ops-log"}, []string{"theirs"}, nil},
		{"fay scope list hides orders", "fay", http.MethodGet, scopeAcme, "", http.StatusOK, "", nil, nil, false, []string{"ops-log"}, []string{"orders"}, nil},
		{"read sponsor is in the name list", "spon-read", http.MethodGet, "/api/v1/cluster/namespaces?q=childr", "", http.StatusOK, "", nil, nil, false, []string{"childr"}, nil, nil},
		{"mallory does not list orders", "mallory", http.MethodGet, "/api/v1/cluster/namespaces?q=orders", "", http.StatusOK, "", nil, nil, false, nil, []string{"orders"}, nil},
		{"class counts match the page", "ana", http.MethodGet, "/api/v1/cluster/namespaces?q=&counts=true", "", http.StatusOK, "", nil, nil, false, []string{"orders"}, []string{"gone", "theirs"}, []string{"orders"}},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			runAccessCase(t, ts, tok, row)
		})
	}

	// The grant list and the graph describe the same world.
	adminGrants := grantRows(t, call(t, ts, http.MethodGet, "/api/v1/tenant/grants", admin, ""))
	wantGrant(t, adminGrants, "cy", "orders", "direct", "read", true)
	wantGrant(t, adminGrants, "cy", "orders", "reviewers", "write", false)
	wantGrant(t, adminGrants, "ana", "orders", "reviewers", "write", false)
	wantGrant(t, adminGrants, "ana", "orders", "readers", "read", false)
	wantGrant(t, adminGrants, "nix", "orders", "direct", "none", true)
	wantGrant(t, adminGrants, "more", "orders", "direct", "write", true)
	if grantListed(adminGrants, "stale", "orders") || grantListed(adminGrants, "ana", "theirs") {
		t.Fatalf("stale or cross-tenant team row is in the list: %+v", adminGrants)
	}

	ownerGrants := grantRows(t, call(t, ts, http.MethodGet, "/api/v1/tenant/grants", tok["own"], ""))
	wantGrant(t, ownerGrants, "ana", "orders", "reviewers", "write", false)
	if grantListed(ownerGrants, "gil", "ops-log") {
		t.Fatalf("the owner of orders listed ops-log: %+v", ownerGrants)
	}

	var graph struct {
		GrantedCounts map[string]map[string]int `json:"granted_counts"`
	}
	decode(t, call(t, ts, http.MethodGet, "/api/v1/tenant/graph", admin, ""), &graph)
	count := func(user, access string) int {
		t.Helper()
		return graph.GrantedCounts[idOf(user)][access]
	}

	if count("ana", "write") != 1 || count("ana", "read") != 0 {
		t.Fatalf("ana counts = %v, want one write", graph.GrantedCounts[idOf("ana")])
	}

	if count("cy", "read") != 1 || count("cy", "write") != 0 {
		t.Fatalf("cy counts = %v, want one read", graph.GrantedCounts[idOf("cy")])
	}

	if count("nix", "read") != 0 || count("nix", "write") != 0 || count("stale", "write") != 0 {
		t.Fatalf("none and stale counted: nix %v stale %v", graph.GrantedCounts[idOf("nix")], graph.GrantedCounts[idOf("stale")])
	}

	if _, ok := graph.GrantedCounts[idOf("ana")]["none"]; ok {
		t.Fatal("granted_counts has a none key")
	}

	// Rule 8. The owner may not save or delete a direct grant when a team
	// grants that namespace. An administrator with manage may.
	runAccessCase(t, ts, tok, accessCase{"owner cannot save a direct grant over a team", "own", http.MethodPost, "/api/v1/tenant/grants", `{"username":"overlay","namespace":"orders","access":"read"}`, http.StatusForbidden, "The team reviewers grants this namespace.", nil, nil, false, nil, nil, nil})
	runAccessCase(t, ts, tok, accessCase{"owner cannot delete a direct grant over a team", "own", http.MethodDelete, "/api/v1/tenant/grants?username=overlay&namespace=orders", "", http.StatusForbidden, "The team reviewers grants this namespace.", nil, nil, false, nil, nil, nil})
	runAccessCase(t, ts, tok, accessCase{"admin saves a direct grant over a team", "alice", http.MethodPost, "/api/v1/tenant/grants", `{"username":"overlay","namespace":"orders","access":"read"}`, http.StatusOK, "overlay", nil, nil, false, nil, nil, nil})
	runAccessCase(t, ts, tok, accessCase{"admin deletes that direct grant", "alice", http.MethodDelete, "/api/v1/tenant/grants?username=overlay&namespace=orders", "", http.StatusOK, "overlay", nil, nil, false, nil, nil, nil})
	runAccessCase(t, ts, tok, accessCase{"owner cannot set kinds", "own", http.MethodPost, "/api/v1/tenant/grants", `{"username":"fay","namespace":"orders","access":"write","kinds":["post.decision"]}`, http.StatusForbidden, "only a tenant administrator", nil, nil, false, nil, nil, nil})
	runAccessCase(t, ts, tok, accessCase{"admin with read only cannot open grants", "adminRO", http.MethodPost, "/api/v1/tenant/grants", `{"username":"fay","namespace":"orders","access":"write","kinds":["post.decision"]}`, http.StatusForbidden, "lacks the own capability", nil, nil, false, nil, nil, nil})
	runAccessCase(t, ts, tok, accessCase{"a new grant on a retired seat", "alice", http.MethodPost, "/api/v1/tenant/grants", `{"username":"old","namespace":"orders","access":"write"}`, http.StatusNotFound, "not a live member", nil, nil, false, nil, nil, nil})
	runAccessCase(t, ts, tok, accessCase{"owner cannot set allowed kinds", "own", http.MethodPut, "/api/v1/cluster/namespaces/orders/allowed-kinds", rules, http.StatusForbidden, "only a tenant administrator", nil, nil, false, nil, nil, nil})
	runAccessCase(t, ts, tok, accessCase{"admin with manage sets allowed kinds", "adminMg", http.MethodPut, "/api/v1/cluster/namespaces/orders/allowed-kinds", rules, http.StatusOK, "orders", nil, nil, false, nil, nil, nil})

	// The access views (RFC-0039 §6.3 Routes): their readers, then the
	// oracle over this matrix's seats and namespaces.
	for _, c := range []accessCase{
		{"a seat reads its own access", "ana", http.MethodGet, "/api/v1/tenant/access/seat", "", http.StatusOK, "", nil, nil, false, nil, nil, nil},
		{"a seat reads another's access", "ana", http.MethodGet, "/api/v1/tenant/access/seat?username=ben", "", http.StatusNotFound, "", nil, nil, false, nil, nil, nil},
		{"admin with manage reads a seat", "alice", http.MethodGet, "/api/v1/tenant/access/seat?username=ben", "", http.StatusOK, "", nil, nil, false, nil, nil, nil},
		{"admin key with manage but no read", "adminMg", http.MethodGet, "/api/v1/tenant/access/seat?username=ben", "", http.StatusForbidden, "lacks the read capability", nil, nil, false, nil, nil, nil},
		{"admin with read only reads a seat", "adminRO", http.MethodGet, "/api/v1/tenant/access/seat?username=ben", "", http.StatusNotFound, "", nil, nil, false, nil, nil, nil},
		{"a member with manage, not admin, reads a seat", "mgrKey", http.MethodGet, "/api/v1/tenant/access/seat?username=ben", "", http.StatusNotFound, "", nil, nil, false, nil, nil, nil},
		{"a retired seat's access", "alice", http.MethodGet, "/api/v1/tenant/access/seat?username=old", "", http.StatusNotFound, "", nil, nil, false, nil, nil, nil},
		{"the owner reads who reaches orders", "own", http.MethodGet, "/api/v1/tenant/access/namespace?namespace=orders", "", http.StatusOK, "", nil, nil, false, nil, nil, nil},
		{"a team member reads who reaches orders", "ana", http.MethodGet, "/api/v1/tenant/access/namespace?namespace=orders", "", http.StatusNotFound, "", nil, nil, false, nil, nil, nil},
		{"the owner's sponsor reads who reaches it", "spon-own", http.MethodGet, "/api/v1/tenant/access/namespace?namespace=childo", "", http.StatusNotFound, "", nil, nil, false, nil, nil, nil},
		{"the owner of a namespace in the trash", "trasher", http.MethodGet, "/api/v1/tenant/access/namespace?namespace=gone", "", http.StatusNotFound, "", nil, nil, false, nil, nil, nil},
		{"another tenant", "mallory", http.MethodGet, "/api/v1/tenant/access/namespace?namespace=orders", "", http.StatusNotFound, "", nil, nil, false, nil, nil, nil},
		// Not in the closed table of routes an application may call.
		{"an application in its own tenant", "app", http.MethodGet, "/api/v1/tenant/access/namespace?namespace=desk-ns&tenant=" + tenant, "", http.StatusForbidden, "an application may not call this route", nil, nil, false, nil, nil, nil},
	} {
		runAccessCase(t, ts, tok, c)
	}

	seats := append([]string{"alice"}, people...)
	seats = slices.DeleteFunc(seats, func(u string) bool { return u == "old" }) // retired: no ticket, no view
	seats = append(seats, "ana-bot", "ben-bot", "pipe")
	assertViewsMatchTicket(t, ts, tok, seats, []string{"orders", "ops-log", "childr", "childo", "botns"})
}

func runAccessCase(t *testing.T, ts *httptest.Server, tok map[string]string, c accessCase) {
	t.Helper()
	var resp *http.Response
	if c.who == "OP" {
		resp = opCall(t, ts, c.method, c.path, c.body)
	} else {
		resp = call(t, ts, c.method, c.path, tok[c.who], c.body)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	// status 0 means the wall only: a seat that may see the record is
	// not answered 404. The member call may still fail closed.
	if c.status == 0 {
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			t.Fatalf("got %d %s, want the record wall to allow", resp.StatusCode, raw)
		}

		return
	}

	if resp.StatusCode != c.status || (c.text != "" && !strings.Contains(string(raw), c.text)) {
		t.Fatalf("got %d %s, want %d containing %q", resp.StatusCode, raw, c.status, c.text)
	}

	if c.verbs != nil || c.noKinds || c.kinds != nil {
		var got struct {
			Verbs []string `json:"verbs"`
			Kinds []string `json:"kinds"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}

		if c.verbs != nil && !reflect.DeepEqual(got.Verbs, c.verbs) {
			t.Fatalf("verbs %v, want %v", got.Verbs, c.verbs)
		}

		if c.noKinds && got.Kinds != nil {
			t.Fatalf("kinds %v, want none", got.Kinds)
		}

		if c.kinds != nil && !reflect.DeepEqual(got.Kinds, c.kinds) {
			t.Fatalf("kinds %v, want %v", got.Kinds, c.kinds)
		}

		if strings.Contains(string(raw), `"source"`) {
			t.Fatal("the ticket answer has a source field")
		}
	}

	if c.has != nil || c.lacks != nil || c.once != nil {
		var page struct {
			Namespaces []struct {
				Namespace string `json:"namespace"`
			} `json:"namespaces"`
			Counts *struct {
				All int `json:"all"`
			} `json:"counts"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}

		got := map[string]int{}
		for _, ns := range page.Namespaces {
			got[ns.Namespace]++
		}

		for _, ns := range c.has {
			if got[ns] == 0 {
				t.Fatalf("list has no %s in %v", ns, got)
			}
		}

		for _, ns := range c.lacks {
			if got[ns] != 0 {
				t.Fatalf("list has %s", ns)
			}
		}

		for _, ns := range c.once {
			if got[ns] != 1 {
				t.Fatalf("%s is listed %d times", ns, got[ns])
			}
		}

		if page.Counts != nil && page.Counts.All != len(page.Namespaces) {
			t.Fatalf("counts.all %d, page %d", page.Counts.All, len(page.Namespaces))
		}
	}
}

type listedGrant struct {
	Username     string   `json:"username"`
	Namespace    string   `json:"namespace"`
	Access       string   `json:"access"`
	Source       string   `json:"source"`
	ReplacesTeam bool     `json:"replaces_team"`
	Kinds        []string `json:"kinds"`
}

func grantRows(t *testing.T, resp *http.Response) []listedGrant {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("grant list: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Grants []listedGrant `json:"grants"`
	}
	decode(t, resp, &out)
	return out.Grants
}

func grantListed(rows []listedGrant, user, ns string) bool {
	for _, g := range rows {
		if g.Username == user && g.Namespace == ns {
			return true
		}
	}

	return false
}

func wantGrant(t *testing.T, rows []listedGrant, user, ns, source, access string, replaces bool) {
	t.Helper()
	for _, g := range rows {
		if g.Username == user && g.Namespace == ns && g.Source == source {
			if g.Access != access || g.ReplacesTeam != replaces {
				t.Fatalf("%s %s %s: got access %s replaces %v, want %s %v", user, ns, source, g.Access, g.ReplacesTeam, access, replaces)
			}

			if source == "direct" && user == "more" && !reflect.DeepEqual(g.Kinds, []string{"post.decision", "post.extra"}) {
				t.Fatalf("more kinds %v", g.Kinds)
			}

			return
		}
	}

	t.Fatalf("no grant %s %s source %s in %+v", user, ns, source, rows)
}
