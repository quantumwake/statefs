package api_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/assertion"
	"github.com/quantumwake/statefs/pkg/identityfile"
)

// invitedKey is a host's freshly generated keypair plus the proof of
// possession an invitation demands: base64url ed25519 over
// SHA-256(token) ‖ public key.
type invitedKey struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
	b64  string
}

func newInvitedKey(t *testing.T) invitedKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	return invitedKey{pub: pub, priv: priv, b64: base64.StdEncoding.EncodeToString(pub)}
}

func (k invitedKey) proof(token string) string {
	return base64.RawURLEncoding.EncodeToString(ed25519.Sign(k.priv, identityfile.InvitationProofMessage(token, k.pub)))
}

// fingerprint is the username suffix an invitation derives from the key.
func (k invitedKey) fingerprint() string {
	sum := sha256.Sum256(k.pub)
	return hex.EncodeToString(sum[:4])
}

// redeemBody builds a /auth/enroll request for an invitation.
func redeemBody(token string, k invitedKey, label, proof string, extra string) string {
	body := fmt.Sprintf(`{"token":%q,"public_key":%q,"label":%q,"proof":%q`, token, k.b64, label, proof)
	if extra != "" {
		body += "," + extra
	}

	return body + "}"
}

// mintInvitation posts a policy and answers the raw token and its id.
func mintInvitation(t *testing.T, ts *httptest.Server, admin, body string) (token, id string) {
	t.Helper()
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/invitations", admin, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint invitation %s: %d", body, resp.StatusCode)
	}

	var out struct {
		Token      string `json:"token"`
		EnrollURL  string `json:"enroll_url"`
		Invitation struct {
			ID string `json:"id"`
		} `json:"invitation"`
	}
	decode(t, resp, &out)
	if !strings.HasPrefix(out.Token, "in_") {
		t.Fatalf("invitation token must carry the in_ prefix: %q", out.Token)
	}

	// The token always rides in the FRAGMENT; a protected token adds the
	// non-secret ?p=1 hint before it.
	if !strings.HasSuffix(out.EnrollURL, "#"+out.Token) || !strings.Contains(out.EnrollURL, "/enroll") {
		t.Fatalf("enroll_url must be <installation>/enroll[?p=1]#<token>: %q", out.EnrollURL)
	}

	return out.Token, out.Invitation.ID
}

// TestInvitationEnrollment is the security bar for the policy-bound
// token (RFC-0011 amendment §12.5): what a redemption creates, what
// it may never widen, that a use is spent exactly once, and that a
// revoked or foreign invitation is simply unknown.
func TestInvitationEnrollment(t *testing.T) {
	ts, _, _ := identityHarness(t)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("setup %s: %d", what, resp.StatusCode)
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`), "acme")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","display_name":"Other","admin":{"username":"mallory","password":"m"}}`), "other")
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	mallory, _ := exchange(t, ts, `{"username":"mallory","password":"m"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"dana","password":"k"}`), "seat dana")
	dana, _ := exchange(t, ts, `{"username":"dana","password":"k"}`, http.StatusOK)

	// ── a reusable, ephemeral agent invitation sponsored by a plain member ──
	token, invID := mintInvitation(t, ts, alice,
		`{"kind":"agent","caps":["read","write","own"],"name_prefix":"dana","uses":0,"ephemeral":true,"sponsor":"dana","labels":{"persona":"coder"}}`)

	// Redemption creates the identity, the seat and the key in one step.
	k1 := newInvitedKey(t)
	resp := call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(token, k1, "session-1", k1.proof(token), ""))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("redeem: %d", resp.StatusCode)
	}

	var made struct {
		Identity struct {
			Username string `json:"username"`
			Kind     string `json:"kind"`
		} `json:"identity"`
		Membership struct {
			Tenant    string  `json:"tenant"`
			IsAdmin   bool    `json:"is_admin"`
			Sponsor   string  `json:"sponsor"`
			SponsorID *string `json:"sponsor_id"`
			InvitedBy *string `json:"invited_by"`
		} `json:"membership"`
		Authenticator struct {
			Caps  []string `json:"caps"`
			Kind  string   `json:"kind"`
			Label string   `json:"label"`
		} `json:"authenticator"`
	}
	decode(t, resp, &made)

	if want := "dana-" + k1.fingerprint(); made.Identity.Username != want {
		t.Errorf("username %q, want %q (<prefix>-<key fingerprint>)", made.Identity.Username, want)
	}

	if made.Identity.Kind != "agent" {
		t.Errorf("kind %q, want agent (the policy's, never the host's choice)", made.Identity.Kind)
	}

	if made.Membership.Tenant != "acme" || made.Membership.IsAdmin {
		t.Errorf("seat must be a plain member of the minting tenant: %+v", made.Membership)
	}

	if made.Membership.SponsorID == nil || made.Membership.InvitedBy == nil || *made.Membership.InvitedBy != invID {
		t.Errorf("seat must record its sponsor and the invitation that made it: %+v", made.Membership)
	}

	if got := strings.Join(made.Authenticator.Caps, ","); got != "read,write,own" {
		t.Errorf("key caps %q, want the policy's read,write,own", got)
	}

	if made.Authenticator.Kind != "public_key" || made.Authenticator.Label != "session-1" {
		t.Errorf("authenticator %+v", made.Authenticator)
	}

	// The identity it made can exchange, and its token is a member seat
	// with exactly the key's caps — redemption widens nothing.
	agentTok, claims := exchange(t, ts, `{"assertion":"`+assertion.Sign(k1.priv, made.Identity.Username, time.Now())+`"}`, http.StatusOK)
	if agentTok == "" {
		t.Fatal("invited identity could not exchange by assertion")
	}

	cl, _ := claims["claims"].(map[string]any)
	if cl["is_admin"] == true {
		t.Errorf("invited identity got an admin seat: %v", cl)
	}

	// ── reusable: a second key mints a SECOND principal ──
	k2 := newInvitedKey(t)
	resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(token, k2, "session-2", k2.proof(token), ""))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second redemption of a reusable invitation: %d", resp.StatusCode)
	}

	var second struct {
		Identity struct {
			Username string `json:"username"`
		} `json:"identity"`
	}
	decode(t, resp, &second)
	if second.Identity.Username == made.Identity.Username {
		t.Errorf("two sessions share one principal: %q", second.Identity.Username)
	}

	// ── proof of possession ──
	k3 := newInvitedKey(t)
	for _, tc := range []struct{ name, proof string }{
		{"missing", ""},
		{"garbage", "not-base64!!"},
		{"another key's", k1.proof(token)},
		{"another token's", k3.proof("in_someone-elses-token")},
	} {
		resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(token, k3, "forged", tc.proof, ""))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("redemption with a %s proof → %d, want 401", tc.name, resp.StatusCode)
		}
	}

	// ── no widening at redemption ──
	resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(token, k3, "greedy", k3.proof(token), `"caps":["read","write","own","manage"]`))
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("widening caps at redemption → %d, want 403", resp.StatusCode)
	}

	// Narrowing is fine, and it is what the key carries.
	resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(token, k3, "narrow", k3.proof(token), `"caps":["read"]`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("narrowing caps at redemption: %d", resp.StatusCode)
	}

	var narrowed struct {
		Authenticator struct {
			Caps []string `json:"caps"`
		} `json:"authenticator"`
	}
	decode(t, resp, &narrowed)
	if strings.Join(narrowed.Authenticator.Caps, ",") != "read" {
		t.Errorf("narrowed key caps %v, want [read]", narrowed.Authenticator.Caps)
	}

	// ── a host-proposed username may not escape the prefix ──
	k4 := newInvitedKey(t)
	resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(token, k4, "squat", k4.proof(token), `"username":"alice-evil"`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a username outside the invitation's prefix → %d, want 400", resp.StatusCode)
	}

	resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(token, k4, "named", k4.proof(token), `"username":"dana-session-7"`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a username under the prefix: %d", resp.StatusCode)
	}

	k5 := newInvitedKey(t)
	resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(token, k5, "clash", k5.proof(token), `"username":"dana-session-7"`))
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("a colliding username → %d, want 409", resp.StatusCode)
	}

	// ── single use: one redemption, then replay is indistinguishable from unknown ──
	once, _ := mintInvitation(t, ts, alice, `{"kind":"service","caps":["read"],"name_prefix":"once","uses":1}`)
	k6, k7 := newInvitedKey(t), newInvitedKey(t)
	if resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(once, k6, "first", k6.proof(once), "")); resp.StatusCode != http.StatusOK {
		t.Fatalf("single-use redemption: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(once, k6, "replay", k6.proof(once), "")); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("replaying a spent invitation → %d, want 401", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(once, k7, "another host", k7.proof(once), "")); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a second host on a spent invitation → %d, want 401", resp.StatusCode)
	}

	// ── revocation ends redemptions; what it already made survives ──
	if resp = call(t, ts, http.MethodDelete, "/api/v1/tenant/invitations/"+invID, alice, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}

	k8 := newInvitedKey(t)
	if resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(token, k8, "late", k8.proof(token), "")); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("redeeming a revoked invitation → %d, want 401", resp.StatusCode)
	}

	if tok, _ := exchange(t, ts, `{"assertion":"`+assertion.Sign(k1.priv, made.Identity.Username, time.Now())+`"}`, http.StatusOK); tok == "" {
		t.Error("revoking an invitation must not disturb the identities it already created")
	}

	if resp = call(t, ts, http.MethodDelete, "/api/v1/tenant/invitations/"+invID, alice, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("re-revoking → %d, want 404", resp.StatusCode)
	}

	// ── the tenant wall: another tenant's invitation is simply unknown ──
	if resp = call(t, ts, http.MethodDelete, "/api/v1/tenant/invitations/"+invID, mallory, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("foreign admin revoked acme's invitation → %d, want 404", resp.StatusCode)
	}

	// ── sponsorship (handoff §2): the sponsor reaches what its agents own ──
	agentNS := "agent-ns"
	if resp = call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", agentTok, `{"namespace":"`+agentNS+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("invited agent could not create a namespace: %d", resp.StatusCode)
	}

	// dana sponsors it: read and write without a grant, and lifecycle too.
	for _, verbs := range []string{"read", "write"} {
		if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns="+agentNS+"&verbs="+verbs, dana, ""); resp.StatusCode != http.StatusOK {
			t.Errorf("sponsor %s ticket on its agent's namespace → %d, want 200", verbs, resp.StatusCode)
		}
	}

	if resp = call(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/"+agentNS, dana, `{"scope":{"k":"v"}}`); resp.StatusCode != http.StatusOK {
		t.Errorf("sponsor re-scoping its agent's namespace → %d, want 200", resp.StatusCode)
	}

	// A peer who sponsors nobody stays out.
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"pat","password":"p"}`), "seat pat")
	pat, _ := exchange(t, ts, `{"username":"pat","password":"p"}`, http.StatusOK)
	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns="+agentNS+"&verbs=read", pat, ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a non-sponsor peer got a ticket on the agent's namespace → %d, want 403", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/"+agentNS, pat, `{"scope":{"k":"v"}}`); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a non-sponsor peer re-scoped the agent's namespace → %d, want 403", resp.StatusCode)
	}

	// Sponsorship does not run the other way: the agent is not dana.
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", dana, `{"namespace":"dana-ns"}`), "dana-ns")
	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=dana-ns&verbs=read", agentTok, ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("an agent read its sponsor's namespace → %d, want 403", resp.StatusCode)
	}
}

// TestInvitationSponsorReadOnly pins the opt-in strict default: an
// invitation minted with sponsor_access read lets the sponsor look, never
// write or re-scope.
func TestInvitationSponsorReadOnly(t *testing.T) {
	ts, _, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("acme: %d", resp.StatusCode)
	}

	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"dana","password":"k"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat dana: %d", resp.StatusCode)
	}

	dana, _ := exchange(t, ts, `{"username":"dana","password":"k"}`, http.StatusOK)
	token, _ := mintInvitation(t, ts, alice,
		`{"kind":"agent","caps":["read","write","own"],"name_prefix":"ro","uses":0,"sponsor":"dana","sponsor_access":"read"}`)

	k := newInvitedKey(t)
	resp := call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(token, k, "s", k.proof(token), ""))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("redeem: %d", resp.StatusCode)
	}

	var made struct {
		Identity struct {
			Username string `json:"username"`
		} `json:"identity"`
	}
	decode(t, resp, &made)
	agentTok, _ := exchange(t, ts, `{"assertion":"`+assertion.Sign(k.priv, made.Identity.Username, time.Now())+`"}`, http.StatusOK)
	if resp = call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", agentTok, `{"namespace":"ro-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("agent namespace: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=ro-ns&verbs=read", dana, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("read-only sponsor read ticket → %d, want 200", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=ro-ns&verbs=write", dana, ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("read-only sponsor write ticket → %d, want 403", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/ro-ns", dana, ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("read-only sponsor deleted its agent's namespace → %d, want 403", resp.StatusCode)
	}

	// A grant can give the sponsor more than the sponsorship does, and a
	// read grant takes nothing away.
	for _, step := range []struct {
		access string
		write  int
	}{{"read", http.StatusForbidden}, {"write", http.StatusOK}} {
		if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/grants", alice, `{"username":"dana","namespace":"ro-ns","access":"`+step.access+`"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("grant %s to the sponsor: %d", step.access, resp.StatusCode)
		}

		for verb, want := range map[string]int{"read": http.StatusOK, "write": step.write} {
			if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=ro-ns&verbs="+verb, dana, ""); resp.StatusCode != want {
				t.Errorf("sponsor with a %s grant: %s ticket → %d, want %d", step.access, verb, resp.StatusCode, want)
			}
		}
	}
}

// TestReadSponsorSeesNamespaceMeta pins the record route to the ticket.
// A sponsor with sponsor_access read can already mint a read ticket.
// metaVisibleTo used sponsorOwns, so the same seat got 404 on the record.
// A seat that sponsors nobody still gets 404.
func TestReadSponsorSeesNamespaceMeta(t *testing.T) {
	ts, _, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("acme: %d", resp.StatusCode)
	}

	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"dana","password":"k"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat dana: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"pat","password":"p"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat pat: %d", resp.StatusCode)
	}

	dana, _ := exchange(t, ts, `{"username":"dana","password":"k"}`, http.StatusOK)
	pat, _ := exchange(t, ts, `{"username":"pat","password":"p"}`, http.StatusOK)
	token, _ := mintInvitation(t, ts, alice,
		`{"kind":"agent","caps":["read","write","own"],"name_prefix":"ro","uses":0,"sponsor":"dana","sponsor_access":"read"}`)

	k := newInvitedKey(t)
	resp := call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(token, k, "s", k.proof(token), ""))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("redeem: %d", resp.StatusCode)
	}

	var made struct {
		Identity struct {
			Username string `json:"username"`
		} `json:"identity"`
	}
	decode(t, resp, &made)
	agentTok, _ := exchange(t, ts, `{"assertion":"`+assertion.Sign(k.priv, made.Identity.Username, time.Now())+`"}`, http.StatusOK)
	if resp = call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", agentTok, `{"namespace":"ro-ns","scope":{"purpose":"test"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("agent namespace: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ro-ns", agentTok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("owner record: %d, want 200", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ro-ns", dana, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("read sponsor record: %d, want 200", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ro-ns", pat, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("non-sponsor record: %d, want 404", resp.StatusCode)
	}

	// The index detail route uses the same check. It does not need a
	// live member: the answer is the declaration, and this namespace
	// has none.
	if resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ro-ns/indexes", dana, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("read sponsor index detail: %d, want 200", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ro-ns/indexes", pat, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("non-sponsor index detail: %d, want 404", resp.StatusCode)
	}

	// The columns route uses the same check, then asks a live member.
	// This harness registers a group and no member, so it cannot answer
	// 200. The non-sponsor still stops at the check.
	if resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ro-ns/columns", pat, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("non-sponsor columns: %d, want 404", resp.StatusCode)
	}

	// In the trash a read sponsor does not see the record. trashVisibleTo
	// asks sponsorOwns, which is own only. That matches the ticket.
	if resp = call(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/ro-ns", agentTok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("owner delete: %d, want 200", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ro-ns", dana, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("read sponsor record in the trash: %d, want 404", resp.StatusCode)
	}
}

// TestTokenPassphrase is the security bar for the §1a second secret, on
// BOTH token kinds: an unprotected token behaves exactly as before, a
// protected one refuses without the phrase and is not spent, a wrong
// phrase is counted, and the fifth wrong phrase destroys the token.
func TestTokenPassphrase(t *testing.T) {
	ts, _, _ := identityHarness(t)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("setup %s: %d", what, resp.StatusCode)
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`), "acme")
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"etl","kind":"service"}`), "seat etl")

	// ── minting stays optional, and says so ──
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", alice, `{"username":"etl","caps":["read"]}`)
	var plain struct {
		Token              string `json:"token"`
		EnrollURL          string `json:"enroll_url"`
		Passphrase         string `json:"passphrase"`
		PassphraseRequired bool   `json:"passphrase_required"`
		Advice             string `json:"advice"`
	}
	decode(t, resp, &plain)
	if plain.PassphraseRequired || plain.Passphrase != "" {
		t.Errorf("an unasked-for passphrase appeared: %+v", plain)
	}

	if plain.Advice == "" {
		t.Error("minting without a passphrase must nudge (optional, but recommended)")
	}

	if strings.Contains(plain.EnrollURL, "p=1") {
		t.Errorf("an unprotected URL must carry no hint: %q", plain.EnrollURL)
	}

	// It still enrolls with no passphrase at all — nothing about the
	// existing path changed.
	k := newInvitedKey(t)
	if resp = call(t, ts, http.MethodPost, "/auth/enroll", "", `{"token":"`+plain.Token+`","public_key":"`+k.b64+`","label":"plain"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("unprotected enrollment: %d", resp.StatusCode)
	}

	// ── a generated passphrase comes back once, and never in the URL ──
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", alice, `{"username":"etl","caps":["read"],"generate_passphrase":true}`)
	var prot struct {
		Token              string `json:"token"`
		EnrollURL          string `json:"enroll_url"`
		Passphrase         string `json:"passphrase"`
		PassphraseRequired bool   `json:"passphrase_required"`
		Advice             string `json:"advice"`
	}
	decode(t, resp, &prot)
	if !prot.PassphraseRequired || len(strings.Split(prot.Passphrase, "-")) != 6 {
		t.Fatalf("want a six-word phrase and a protected token: %+v", prot)
	}

	if prot.Advice != "" {
		t.Errorf("a protected token needs no nudge: %q", prot.Advice)
	}

	if strings.Contains(prot.EnrollURL, prot.Passphrase) || !strings.Contains(prot.EnrollURL, "p=1") {
		t.Errorf("the passphrase must never be in the URL, and the hint must be: %q", prot.EnrollURL)
	}

	if !strings.HasSuffix(prot.EnrollURL, "#"+prot.Token) {
		t.Errorf("the token still rides in the fragment: %q", prot.EnrollURL)
	}

	// ── missing: 401 passphrase_required, token NOT spent, NOT counted ──
	k2 := newInvitedKey(t)
	body := func(tok, pass string, key invitedKey) string {
		return `{"token":"` + tok + `","public_key":"` + key.b64 + `","label":"host","passphrase":"` + pass + `"}`
	}
	for i := 0; i < 8; i++ { // more probes than the five-guess budget
		resp = call(t, ts, http.MethodPost, "/auth/enroll", "", `{"token":"`+prot.Token+`","public_key":"`+k2.b64+`","label":"host"}`)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("probe %d without a passphrase → %d, want 401", i, resp.StatusCode)
		}

		var e struct{ Code string }
		decode(t, resp, &e)
		if e.Code != "passphrase_required" {
			t.Fatalf("probe %d code %q, want passphrase_required", i, e.Code)
		}
	}

	// ── wrong: counted; the fifth burns the token ──
	for i := 1; i <= 5; i++ {
		resp = call(t, ts, http.MethodPost, "/auth/enroll", "", body(prot.Token, "not-the-phrase", k2))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong passphrase %d → %d, want 401", i, resp.StatusCode)
		}
	}

	// The correct phrase now fails too: the token is gone, not merely locked.
	if resp = call(t, ts, http.MethodPost, "/auth/enroll", "", body(prot.Token, prot.Passphrase, k2)); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a token burnt by five wrong passphrases still redeemed → %d", resp.StatusCode)
	}

	// ── the happy path, on a fresh token ──
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", alice, `{"username":"etl","caps":["read"],"passphrase":"correct horse battery"}`)
	var typed struct {
		Token              string `json:"token"`
		Passphrase         string `json:"passphrase"`
		PassphraseRequired bool   `json:"passphrase_required"`
	}
	decode(t, resp, &typed)
	if !typed.PassphraseRequired {
		t.Error("a typed passphrase must protect the token")
	}

	if typed.Passphrase != "" {
		t.Error("a passphrase the admin typed must never be echoed back")
	}

	k3 := newInvitedKey(t)
	if resp = call(t, ts, http.MethodPost, "/auth/enroll", "", body(typed.Token, "wrong", k3)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong passphrase → %d", resp.StatusCode)
	}

	// A wrong guess did not spend it: the right phrase still works.
	if resp = call(t, ts, http.MethodPost, "/auth/enroll", "", body(typed.Token, "correct horse battery", k3)); resp.StatusCode != http.StatusOK {
		t.Fatalf("correct passphrase after a wrong one → %d, want 200", resp.StatusCode)
	}

	// ── invitations: the same gate, and five wrong tries REVOKE ──
	inv, invID := mintInvitation(t, ts, alice, `{"kind":"agent","caps":["read"],"name_prefix":"ag","uses":0,"generate_passphrase":true}`)
	phrase := invitationPassphrase(t, ts, alice, `{"kind":"agent","caps":["read"],"name_prefix":"ph","uses":0,"generate_passphrase":true}`)
	if len(strings.Split(phrase, "-")) != 6 {
		t.Fatalf("invitation passphrase %q", phrase)
	}

	k4 := newInvitedKey(t)
	resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(inv, k4, "s", k4.proof(inv), ""))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("redeeming a protected invitation without the phrase → %d, want 401", resp.StatusCode)
	}

	var code struct{ Code string }
	decode(t, resp, &code)
	if code.Code != "passphrase_required" {
		t.Errorf("invitation code %q, want passphrase_required", code.Code)
	}

	for i := 1; i <= 5; i++ {
		resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(inv, k4, "s", k4.proof(inv), `"passphrase":"nope"`))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong invitation passphrase %d → %d", i, resp.StatusCode)
		}
	}

	// Five wrong tries revoked it — and the console can see that it is gone.
	resp = call(t, ts, http.MethodDelete, "/api/v1/tenant/invitations/"+invID, alice, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("an invitation revoked by five wrong passphrases → revoke %d, want 404 (already revoked)", resp.StatusCode)
	}
}

// invitationPassphrase mints an invitation asking for a generated phrase
// and answers it, asserting it never rides in the URL.
func invitationPassphrase(t *testing.T, ts *httptest.Server, admin, body string) string {
	t.Helper()
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/invitations", admin, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint: %d", resp.StatusCode)
	}

	var out struct {
		EnrollURL          string `json:"enroll_url"`
		Passphrase         string `json:"passphrase"`
		PassphraseRequired bool   `json:"passphrase_required"`
		Invitation         struct {
			PassphraseRequired bool `json:"passphrase_required"`
		} `json:"invitation"`
	}
	decode(t, resp, &out)
	if !out.PassphraseRequired || !out.Invitation.PassphraseRequired {
		t.Fatalf("invitation must report itself protected: %+v", out)
	}

	if out.Passphrase == "" || strings.Contains(out.EnrollURL, out.Passphrase) {
		t.Fatalf("passphrase missing, or leaked into the URL: %+v", out)
	}

	return out.Passphrase
}
