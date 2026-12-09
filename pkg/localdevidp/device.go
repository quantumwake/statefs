// device.go is the MOCK provider's device authorization grant (RFC 8628),
// for a native client on a machine with no browser (an agent's shell, a
// container): the tool shows a short code, the person types it into
// /device on any machine that has a browser, and the tool polls the
// token endpoint until the sign-in is approved.
//
//  1. POST /device_authorization client_id=&scope=openid[ offline_access]
//     answers device_code (the tool's secret), user_code (8 letters of
//     userCodeAlphabet, shown as XXXX-XXXX), verification_uri (/device),
//     verification_uri_complete (the code already filled in), expires_in
//     (DeviceCodeTTL) and interval (DeviceInterval). Only a NATIVE client
//     (native.go) may start one, and at most MaxOutstanding may be
//     outstanding at once.
//  2. GET /device[?user_code=] renders the MOCK page; POST /device takes
//     the user code, a username (or the user's email) and its password — only a REGISTERED user
//     (store.go) approves, and an unknown username gets the same refusal
//     as a wrong password — and approves or denies. A user code is good
//     once. With -allow-signup the page links to the sign-up page.
//  3. POST /token grant_type=urn:ietf:params:oauth:grant-type:device_code
//     &device_code=&client_id= answers, per RFC 8628 §3.5:
//     authorization_pending while nobody has approved; slow_down when
//     polled faster than the interval (and the interval grows by
//     DeviceSlowDown); access_denied once denied; expired_token past
//     expires_in; and on approval the token response, once — with a
//     refresh token when the scope asked for offline_access (refresh.go).
//
// Guessing (RFC 8628 §5.1) is held off two ways, so that no one caller
// can lock everyone else out:
//
//   - Per SOURCE ADDRESS: a source's wrong entries (an unknown code, or an
//     unknown username or wrong password) count against UserCodeMaxFailures per
//     UserCodeFailureWindow; past it, that source's every entry is
//     refused (429) until the window passes. 5 guesses a minute at 20^8
//     codes is hopeless. The source is the connection's address, or —
//     only when the provider is told it sits behind a proxy that sets the
//     header itself (TrustForwardedFor; the kind demo's ingress-nginx
//     overwrites any X-Forwarded-For a client sends) — the last
//     X-Forwarded-For entry. At most MaxOutstanding sources are tracked;
//     a new source past that is refused until old windows lapse.
//   - Per USER CODE: UserCodeMaxPasswordFailures wrong passwords against
//     one code deny that authorization (the tool then sees
//     access_denied), so a known code is no handle for guessing a
//     password.
//
// Each decision on /device (the source's window, the code's state, the
// count) is one step under the lock, so concurrent entries cannot slip
// past the limits. The password is checked (bcrypt, slow on purpose)
// just BEFORE that step, outside the lock, so one entry's hashing never
// holds up the others; the step then counts its outcome.
//
// The id_token is the browser sign-in's (loginClaims): the same username
// is the same sub, so the same seat, whichever flow signed it in.
package localdevidp

import (
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DeviceGrantType is the token endpoint's grant_type for a device code.
const DeviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"

// The device grant's timings and limits.
const (
	DeviceCodeTTL               = 10 * time.Minute // a device_code (and its user_code) lives this long
	DeviceInterval              = 5 * time.Second  // the poll interval a client is told
	DeviceSlowDown              = 5 * time.Second  // added to a client's interval on every slow_down
	UserCodeMaxFailures         = 5                // wrong entries on /device per source per window
	UserCodeFailureWindow       = time.Minute
	UserCodeMaxPasswordFailures = 5 // wrong passwords against one user code before it is denied
)

// userCodeAlphabet is RFC 8628 §6.1's: 20 consonants, no vowels (no
// words), no look-alike digits. 8 of them is 20^8 ≈ 2.6e10 codes.
const userCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"

const userCodeLen = 8

// deviceState is where one device authorization stands.
type deviceState int

const (
	devicePending deviceState = iota
	deviceApproved
	deviceDenied
)

// deviceAuth is one outstanding device authorization.
type deviceAuth struct {
	clientID   string
	scope      string
	userCode   string
	expires    time.Time
	interval   time.Duration
	lastPoll   time.Time
	state      deviceState
	username   string
	authTime   time.Time
	pwFailures int // wrong passwords entered against this code
}

// failureWindow is one source's wrong entries in its current window.
type failureWindow struct {
	count int
	since time.Time
}

// deviceStore is the device grant's state, under codeFlow's lock.
type deviceStore struct {
	byDevice map[string]*deviceAuth   // device_code → authorization
	byUser   map[string]string        // user_code (normalized) → device_code; gone once approved or denied
	failures map[string]failureWindow // source address → its wrong entries
}

// init makes the maps.
func (d *deviceStore) init() {
	if d.byDevice != nil {
		return
	}

	d.byDevice, d.byUser, d.failures = map[string]*deviceAuth{}, map[string]string{}, map[string]failureWindow{}
}

// drop removes an authorization, and its user code only while that code
// is still its own (a retired code may have been drawn again since).
func (d *deviceStore) drop(deviceCode string) {
	a, ok := d.byDevice[deviceCode]
	if !ok {
		return
	}

	delete(d.byDevice, deviceCode)
	if d.byUser[a.userCode] == deviceCode {
		delete(d.byUser, a.userCode)
	}
}

// handleDeviceAuthorization is POST /device_authorization.
func (p *IdP) handleDeviceAuthorization(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		p.oauthError(w, http.StatusBadRequest, "invalid_request", "bad form")
		return
	}

	c, ok := p.client(r.PostForm.Get("client_id"))
	if !ok {
		p.oauthError(w, http.StatusUnauthorized, "invalid_client", "unknown client_id")
		return
	}

	if !c.Native {
		p.oauthError(w, http.StatusBadRequest, "unauthorized_client", "the device grant is for native clients (-client <id>=native)")
		return
	}

	scope := r.PostForm.Get("scope")
	if !hasScope(scope, "openid") {
		p.oauthError(w, http.StatusBadRequest, "invalid_scope", "scope must include openid")
		return
	}

	deviceCode, userCode, err := p.startDevice(c.ID, scope)
	if errors.Is(err, errStoreFull) {
		p.oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", err.Error())
		return
	}

	if err != nil {
		p.oauthError(w, http.StatusInternalServerError, "server_error", "could not issue a code")
		return
	}

	shown := displayUserCode(userCode)
	w.Header().Set("Cache-Control", "no-store")
	p.respond(w, http.StatusOK, map[string]any{
		"device_code":               deviceCode,
		"user_code":                 shown,
		"verification_uri":          p.Issuer + "/device",
		"verification_uri_complete": p.Issuer + "/device?user_code=" + url.QueryEscape(shown),
		"expires_in":                int(DeviceCodeTTL.Seconds()),
		"interval":                  int(DeviceInterval.Seconds()),
		"note":                      Banner,
	})
}

// startDevice records a new authorization and answers its two codes.
func (p *IdP) startDevice(clientID, scope string) (string, string, error) {
	deviceCode, err := randomToken()
	if err != nil {
		return "", "", err
	}

	now := p.now()
	p.flow.mu.Lock()
	defer p.flow.mu.Unlock()
	d := &p.flow.device
	d.init()
	for k, a := range d.byDevice {
		if now.After(a.expires) {
			d.drop(k)
		}
	}

	if len(d.byDevice) >= MaxOutstanding {
		return "", "", errStoreFull
	}

	userCode, err := newUserCode(d.byUser)
	if err != nil {
		return "", "", err
	}

	d.byDevice[deviceCode] = &deviceAuth{clientID: clientID, scope: scope, userCode: userCode,
		expires: now.Add(DeviceCodeTTL), interval: DeviceInterval}
	d.byUser[userCode] = deviceCode
	return deviceCode, userCode, nil
}

// newUserCode draws a user code no outstanding authorization holds.
func newUserCode(taken map[string]string) (string, error) {
	for {
		b := make([]byte, userCodeLen)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}

		out := make([]byte, userCodeLen)
		for i, v := range b {
			// 256 % 20 = 16: a bias of under 0.1 % per letter, harmless here.
			out[i] = userCodeAlphabet[int(v)%len(userCodeAlphabet)]
		}

		if _, dup := taken[string(out)]; !dup {
			return string(out), nil
		}
	}
}

// displayUserCode is XXXX-XXXX.
func displayUserCode(code string) string {
	return code[:4] + "-" + code[4:]
}

// normalizeUserCode accepts what a person types: any case, with or
// without the dash or spaces. Anything outside the alphabet answers "".
func normalizeUserCode(typed string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(typed) {
		if r == '-' || r == ' ' {
			continue
		}

		if !strings.ContainsRune(userCodeAlphabet, r) {
			return ""
		}

		b.WriteRune(r)
	}

	if b.Len() != userCodeLen {
		return ""
	}

	return b.String()
}

// source answers who a /device entry is counted against (see the file
// doc for when X-Forwarded-For is believed).
func (p *IdP) source(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); p.TrustForwardedFor && xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[len(parts)-1])
	}

	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}

	return host
}

func (p *IdP) handleDeviceGet(w http.ResponseWriter, r *http.Request) {
	p.renderDevice(w, http.StatusOK, pageData{UserCode: r.URL.Query().Get("user_code")})
}

// deviceOutcome is what one /device entry came to.
type deviceOutcome int

const (
	outcomeApproved deviceOutcome = iota
	outcomeDenied
	outcomeLockedOut
	outcomeUnknownCode
	outcomeWrongPassword
	outcomeCodeRevoked // too many wrong passwords: the authorization is denied
)

// deviceEntry is one POST /device.
type deviceEntry struct {
	source   string
	code     string // normalized ("" = not a user code at all)
	approve  bool
	username string
	passOK   bool // the username is registered and the password is theirs
}

// handleDevicePost is the person's answer on /device.
func (p *IdP) handleDevicePost(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		p.renderDevice(w, http.StatusBadRequest, pageData{Error: "bad form"})
		return
	}

	typed := r.PostForm.Get("user_code")
	name := strings.ToLower(strings.TrimSpace(r.PostForm.Get("username")))
	e := deviceEntry{source: p.source(r), code: normalizeUserCode(typed), approve: r.PostForm.Get("action") != "deny",
		username: name}
	page := pageData{UserCode: typed, Username: name}
	if e.approve {
		// A username, or the email of a user (signInName). Checked before
		// the code is looked up, so it says nothing about the code.
		var ok bool
		if e.username, ok = p.signInName(r.Context(), name); !ok {
			page.Error = errBadSignInName.Error()
			p.renderDevice(w, http.StatusBadRequest, page)
			return
		}
	}

	if e.approve {
		e.passOK = p.passwordOK(r.Context(), e.username, r.PostForm.Get("password"))
	}

	outcome, clientID := p.decideDevice(e)
	switch outcome {
	case outcomeApproved:
		p.renderDevice(w, http.StatusOK, pageData{Done: "Approved: " + clientID + " is signed in as " + e.username + ". Return to your device."})
	case outcomeDenied:
		p.renderDevice(w, http.StatusOK, pageData{Done: "Denied. The device was not signed in."})
	case outcomeLockedOut:
		page.Error = "too many wrong entries from here; wait a minute and try again"
		p.renderDevice(w, http.StatusTooManyRequests, page)
	case outcomeWrongPassword:
		p.recordRefusal(DeviceGrantType, "", e.username)
		page.Error = ErrBadCredentials.Error()
		p.renderDevice(w, http.StatusUnauthorized, page)
	case outcomeCodeRevoked:
		p.renderDevice(w, http.StatusUnauthorized, pageData{Error: "too many wrong passwords for this code: it is denied; start the sign-in again on your device"})
	default:
		page.Error = "unknown or expired code"
		p.renderDevice(w, http.StatusBadRequest, page)
	}
}

// decideDevice checks the source's window, finds the code, checks the
// password and settles the authorization — and counts a failure — in one
// step under the lock.
func (p *IdP) decideDevice(e deviceEntry) (deviceOutcome, string) {
	now := p.now()
	p.flow.mu.Lock()
	defer p.flow.mu.Unlock()
	d := &p.flow.device
	d.init()
	win, tracked := d.failures[e.source]
	if tracked && now.Sub(win.since) >= UserCodeFailureWindow {
		win, tracked = failureWindow{}, false
		delete(d.failures, e.source)
	}

	if win.count >= UserCodeMaxFailures || (!tracked && !d.roomForSource(now)) {
		return outcomeLockedOut, ""
	}

	fail := func(o deviceOutcome) (deviceOutcome, string) {
		if win.count == 0 {
			win.since = now
		}

		win.count++
		d.failures[e.source] = win
		return o, ""
	}

	a := d.pendingLocked(e.code, now)
	if a == nil {
		return fail(outcomeUnknownCode)
	}

	if !e.approve {
		d.settle(a, deviceDenied, "", now)
		return outcomeDenied, a.clientID
	}

	if !e.passOK {
		a.pwFailures++
		if a.pwFailures >= UserCodeMaxPasswordFailures {
			d.settle(a, deviceDenied, "", now)
			return fail(outcomeCodeRevoked)
		}

		return fail(outcomeWrongPassword)
	}

	d.settle(a, deviceApproved, e.username, now)
	return outcomeApproved, a.clientID
}

// roomForSource answers whether one more source may be tracked, sweeping
// lapsed windows first.
func (d *deviceStore) roomForSource(now time.Time) bool {
	if len(d.failures) < MaxOutstanding {
		return true
	}

	for k, w := range d.failures {
		if now.Sub(w.since) >= UserCodeFailureWindow {
			delete(d.failures, k)
		}
	}

	return len(d.failures) < MaxOutstanding
}

// pendingLocked answers the pending, unexpired authorization code names.
func (d *deviceStore) pendingLocked(code string, now time.Time) *deviceAuth {
	if code == "" {
		return nil
	}

	a := d.byDevice[d.byUser[code]]
	if a == nil || a.userCode != code || a.state != devicePending || now.After(a.expires) {
		return nil
	}

	return a
}

// settle approves or denies a and retires its user code.
func (d *deviceStore) settle(a *deviceAuth, state deviceState, username string, now time.Time) {
	a.state, a.username, a.authTime = state, username, now
	delete(d.byUser, a.userCode)
}

// handleDeviceGrant is POST /token with grant_type=DeviceGrantType.
func (p *IdP) handleDeviceGrant(w http.ResponseWriter, r *http.Request) {
	l, code, desc := p.pollDevice(r.PostForm.Get("device_code"), r.PostForm.Get("client_id"))
	if code != "" {
		p.oauthError(w, http.StatusBadRequest, code, desc)
		return
	}

	p.answerLogin(r.Context(), w, l, "")
}

// pollDevice answers the approved login, or the RFC 8628 §3.5 error.
func (p *IdP) pollDevice(deviceCode, clientID string) (login, string, string) {
	now := p.now()
	p.flow.mu.Lock()
	defer p.flow.mu.Unlock()
	d := &p.flow.device
	a, ok := d.byDevice[deviceCode]
	if !ok || deviceCode == "" {
		return login{}, "invalid_grant", "unknown or already redeemed device_code"
	}

	if a.clientID != clientID {
		return login{}, "invalid_grant", "device_code was issued to another client"
	}

	if now.After(a.expires) {
		d.drop(deviceCode)
		return login{}, "expired_token", "the device code expired; start again"
	}

	switch a.state {
	case deviceDenied:
		d.drop(deviceCode)
		return login{}, "access_denied", "the sign-in was denied"
	case deviceApproved:
		d.drop(deviceCode)
		return login{grant: DeviceGrantType, clientID: a.clientID, username: a.username, scope: a.scope, authTime: a.authTime}, "", ""
	}

	tooSoon := !a.lastPoll.IsZero() && now.Before(a.lastPoll.Add(a.interval))
	a.lastPoll = now
	if tooSoon {
		a.interval += DeviceSlowDown
		return login{}, "slow_down", "polled faster than the interval; the interval is now " + a.interval.String()
	}

	return login{}, "authorization_pending", "waiting for the person to approve the code"
}
