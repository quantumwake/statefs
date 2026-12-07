// refresh.go is the MOCK provider's refresh tokens, so a long-running
// client (parley's `wait`) can keep presenting fresh id_tokens after the
// first one expires: the directory caps an acting token at the id_token's
// exp, so a client without a refresh token is signed out after LoginTTL.
//
// The rules, as a careful real provider runs them for a public client:
//
//   - A refresh token is issued only when the sign-in asked for scope
//     offline_access (the code grant's /authorize scope, or the device
//     grant's /device_authorization scope).
//   - POST /token grant_type=refresh_token&refresh_token=&client_id=
//     answers a fresh id_token for the same person (same sub, aud, scope
//     claim; new iat and exp; auth_time the original sign-in's; no nonce)
//     and a NEW refresh token: every refresh token is single-use
//     (rotation).
//   - Reuse detection: presenting any earlier token of a FAMILY (every
//     token descended from the same sign-in) revokes the family, because
//     one of the two presenters is not the client it was issued to. Both
//     must then sign in again.
//   - A family lives RefreshTTL from its latest rotation.
//
// How it is stored: one record per family, holding only its CURRENT
// token. A token is "<family>.<secret>", so a presented token names its
// family; one that names a live family but is not its current token is a
// reuse. Rotations therefore never grow the store, and at most
// MaxOutstanding families exist at once (a sign-in past that is refused
// with temporarily_unavailable).
//
// The records live in memory with the codes (codeFlow): a provider
// restart signs every client out, which answers invalid_grant, and the
// client signs in again.
package localdevidp

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"time"
)

// OfflineAccess is the scope that earns a refresh token.
const OfflineAccess = "offline_access"

// RefreshTTL is how long a family stays redeemable after its latest
// rotation.
const RefreshTTL = 7 * 24 * time.Hour

// MaxOutstanding caps each in-memory store — outstanding authorization
// codes, device authorizations, refresh families, tracked /device sources
// — so a flood cannot grow the mock without bound. Past it the provider
// refuses new entries until old ones expire.
const MaxOutstanding = 1000

// errStoreFull is a store at MaxOutstanding.
var errStoreFull = errors.New("localdevidp: too many outstanding sign-ins; try again later")

// refreshFamily is one sign-in's refresh state.
type refreshFamily struct {
	login   login
	current string // the one token that may be redeemed next
	expires time.Time
}

// newRefreshFamily issues the first refresh token of a new family for l.
func (p *IdP) newRefreshFamily(l login) (string, error) {
	family, err := randomToken()
	if err != nil {
		return "", err
	}

	secret, err := randomToken()
	if err != nil {
		return "", err
	}

	token := family + "." + secret
	now := p.now()
	p.flow.mu.Lock()
	defer p.flow.mu.Unlock()
	p.sweepRefreshLocked(now)
	if len(p.flow.refresh) >= MaxOutstanding {
		return "", errStoreFull
	}

	p.flow.refresh[family] = &refreshFamily{login: l, current: token, expires: now.Add(RefreshTTL)}
	return token, nil
}

// sweepRefreshLocked drops expired families (and makes the map).
func (p *IdP) sweepRefreshLocked(now time.Time) {
	if p.flow.refresh == nil {
		p.flow.refresh = map[string]*refreshFamily{}
	}

	for k, f := range p.flow.refresh {
		if now.After(f.expires) {
			delete(p.flow.refresh, k)
		}
	}
}

// rotateRefresh spends presented and makes its successor the family's
// current token, in one step under the lock (so two presenters of the
// same token cannot both win). It answers the login to refresh, the
// successor, and an OAuth error code on refusal.
//
// A scope on the request is checked to be within the original grant
// (RFC 6749 §6) and otherwise ignored: the OAuth scope decides only
// whether a refresh token exists, the id_token's scope claim is the
// provider's LoginScope whatever was asked, and the refresh token keeps
// the original grant.
func (p *IdP) rotateRefresh(presented, clientID, scope string) (login, string, string, string) {
	secret, err := randomToken()
	if err != nil {
		return login{}, "", "server_error", "mint failed"
	}

	familyID, _, ok := strings.Cut(presented, ".")
	if !ok || familyID == "" {
		return login{}, "", "invalid_grant", "unknown refresh token"
	}

	now := p.now()
	p.flow.mu.Lock()
	defer p.flow.mu.Unlock()
	p.sweepRefreshLocked(now)
	f, ok := p.flow.refresh[familyID]
	if !ok {
		return login{}, "", "invalid_grant", "unknown or expired refresh token"
	}

	if f.login.clientID != clientID {
		return login{}, "", "invalid_grant", "refresh token was issued to another client"
	}

	if subtle.ConstantTimeCompare([]byte(f.current), []byte(presented)) != 1 {
		delete(p.flow.refresh, familyID)
		return login{}, "", "invalid_grant", "refresh token was already used: every token of this sign-in is revoked; sign in again"
	}

	if !scopeWithin(scope, f.login.scope) {
		return login{}, "", "invalid_scope", "scope must be within the original sign-in's"
	}

	f.current = familyID + "." + secret
	f.expires = now.Add(RefreshTTL)
	return f.login, f.current, "", ""
}

// handleRefreshGrant is POST /token with grant_type=refresh_token.
func (p *IdP) handleRefreshGrant(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	presented := f.Get("refresh_token")
	if presented == "" {
		p.oauthError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
		return
	}

	l, next, code, desc := p.rotateRefresh(presented, f.Get("client_id"), f.Get("scope"))
	if code == "server_error" {
		p.oauthError(w, http.StatusInternalServerError, code, desc)
		return
	}

	if code != "" {
		p.oauthError(w, http.StatusBadRequest, code, desc)
		return
	}

	l.nonce = "" // a refreshed id_token answers no authentication request
	l.grant = "refresh_token"
	p.answerLogin(r.Context(), w, l, next)
}

// scopeWithin answers whether every item of asked is in granted ("" is).
func scopeWithin(asked, granted string) bool {
	for _, s := range strings.Fields(asked) {
		if !hasScope(granted, s) {
			return false
		}
	}

	return true
}
