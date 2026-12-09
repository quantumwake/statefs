// pages.go renders the provider's MOCK pages: the browser sign-in
// (/authorize, authorize.go), the device sign-in (/device, device.go) and,
// with -allow-signup, the sign-up page (/signup, signup.go), which the
// other two link to only then. All carry the same banner, so no one mistakes either for a real
// provider's page, and the same headers: a CSP that allows no script and
// no framing, no caching, no referrer.
package localdevidp

import (
	"html/template"
	"net/http"
	"net/url"
)

// pageData is what either page renders.
type pageData struct {
	Issuer   string
	Banner   string
	Error    string
	Username string
	Email    string
	Req      authRequest

	// The sign-up page's optional first and last name, as typed.
	GivenName  string
	FamilyName string
	Form       bool

	// UsernameError is a refused username, shown under its field.
	UsernameError string

	// SignupURL links the page to /signup ("" = sign-up is off).
	SignupURL string

	// The device page only.
	UserCode string
	Done     string // the outcome once the code is approved or denied
}

func (p *IdP) renderLogin(w http.ResponseWriter, status int, a authRequest, username, msg string) {
	formAction := "'self'"
	if o := origin(a.RedirectURI); o != "" {
		// Browsers hold the form's redirect to form-action too.
		formAction += " " + o
	}

	p.renderPageCSP(w, status, loginPage, pageData{Error: msg, Username: username, Req: a, Form: true,
		SignupURL: p.signupURL(a)}, formAction)
}

// signupURL is /signup carrying the authorization request a, so a new
// user is signed in straight after; "" when sign-up is off.
func (p *IdP) signupURL(a authRequest) string {
	if !p.AllowSignup {
		return ""
	}

	if a.ClientID == "" {
		return "/signup"
	}

	v := url.Values{"response_type": {a.ResponseType}, "client_id": {a.ClientID}, "redirect_uri": {a.RedirectURI},
		"state": {a.State}, "nonce": {a.Nonce}, "code_challenge": {a.Challenge}, "code_challenge_method": {a.Method},
		"scope": {a.Scope}}
	return "/signup?" + v.Encode()
}

// renderSignup renders the sign-up form, refilled with what was typed
// (typed: Username, Email, GivenName, FamilyName, and UsernameError, a
// refused username's message shown under its field); its form posts to
// itself, and its redirect (when it carries a request) goes to the
// client's origin.
func (p *IdP) renderSignup(w http.ResponseWriter, status int, a authRequest, typed pageData, msg string) {
	formAction := "'self'"
	if o := origin(a.RedirectURI); o != "" {
		formAction += " " + o
	}

	p.renderPageCSP(w, status, signupPage, pageData{Error: msg, Username: typed.Username, Email: typed.Email,
		GivenName: typed.GivenName, FamilyName: typed.FamilyName, UsernameError: typed.UsernameError, Req: a, Form: true}, formAction)
}

// renderSignupDone answers a standalone sign-up.
func (p *IdP) renderSignupDone(w http.ResponseWriter, username string) {
	p.renderPageCSP(w, http.StatusCreated, signupPage, pageData{Done: "Account created: " + username +
		". Sign in with it, or with your email, on the sign-in page or on your device's /device page."}, "'none'")
}

func (p *IdP) renderPage(w http.ResponseWriter, status int, d pageData) {
	p.renderPageCSP(w, status, loginPage, d, "'none'")
}

// renderDevice renders the device page; its form posts to itself only.
func (p *IdP) renderDevice(w http.ResponseWriter, status int, d pageData) {
	d.SignupURL = p.signupURL(authRequest{})
	p.renderPageCSP(w, status, devicePage, d, "'self'")
}

func (p *IdP) renderPageCSP(w http.ResponseWriter, status int, page *template.Template, d pageData, formAction string) {
	d.Issuer, d.Banner = p.Issuer, Banner
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action "+formAction+"; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Local-Development-Only", Banner)
	w.WriteHeader(status)
	_ = page.Execute(w, d)
}

// pageFrame is the shared shell: "top" opens the page and shows the MOCK
// banner ({{template "top" "<what this page does>"}}), "bottom" closes it.
const pageFrame = `{{define "top"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>MOCK sign-in - statefs local development</title>
<style>
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;background:#0b0f17;color:#d7dde8;font:14px/1.5 ui-monospace,SFMono-Regular,Menlo,monospace}
.box{width:24rem;max-width:calc(100vw - 2rem);border:1px solid #2a3344;background:#121826;padding:1.5rem}
.mock{border:2px dashed #e0a526;background:#2a2108;color:#f3c860;padding:.75rem;margin-bottom:1rem}
.mock b{display:block;font-size:15px;letter-spacing:.04em}
.err{color:#ff7a7a;margin:.5rem 0}
.ferr{color:#ff7a7a;font-size:12px;margin-top:.25rem}
.hint{font-size:11px;color:#8a94a7;margin-top:.25rem}
.ok{color:#7ee787;margin:.5rem 0}
label{display:block;font-size:11px;text-transform:uppercase;letter-spacing:.08em;color:#8a94a7;margin-top:.75rem}
input{box-sizing:border-box;width:100%;margin-top:.25rem;padding:.5rem;background:#0b0f17;border:1px solid #2a3344;color:#d7dde8;font:inherit}
button{margin-top:1rem;width:100%;padding:.55rem;background:#1f6feb;border:0;color:#fff;font:inherit;cursor:pointer}
button.deny{background:#3a1d1d}
button.alt{background:#2a3344}
.small{font-size:11px;color:#8a94a7;margin-top:1rem}
a{color:#79b8ff}
</style></head><body><div class="box">
<div class="mock"><b>MOCK sign-in &mdash; local development only</b>
Replace this with your identity provider: any OpenID Connect provider that supports public clients with PKCE (no client secret) runs this same {{.}}. Only a registered user signs in, with the password they registered.</div>
{{end}}{{define "bottom"}}<div class="small">{{.Banner}}<br>issuer {{.Issuer}}</div>
</div></body></html>
{{end}}`

var pageBase = template.Must(template.New("frame").Parse(pageFrame))

func pageWith(name, body string) *template.Template {
	return template.Must(template.Must(pageBase.Clone()).New(name).Parse(body))
}

// authFields carries the authorization request through a form.
const authFields = `{{define "authfields"}}<input type="hidden" name="response_type" value="{{.Req.ResponseType}}">
<input type="hidden" name="client_id" value="{{.Req.ClientID}}">
<input type="hidden" name="redirect_uri" value="{{.Req.RedirectURI}}">
<input type="hidden" name="state" value="{{.Req.State}}">
<input type="hidden" name="nonce" value="{{.Req.Nonce}}">
<input type="hidden" name="code_challenge" value="{{.Req.Challenge}}">
<input type="hidden" name="code_challenge_method" value="{{.Req.Method}}">
<input type="hidden" name="scope" value="{{.Req.Scope}}">{{end}}`

var loginPage = pageWith("login", authFields+`{{template "top" "authorization-code flow"}}
{{if .Error}}<div class="err">{{.Error}}</div>{{end}}
{{if .Form}}<form method="post" action="/authorize">
{{template "authfields" .}}
<label for="username">username or email</label><input id="username" name="username" value="{{.Username}}" autocomplete="username" autofocus required>
<label for="password">password</label><input id="password" name="password" type="password" autocomplete="current-password" required>
<button type="submit">sign in (mock)</button>
</form>
{{if .SignupURL}}<div class="small">No account? <a href="{{.SignupURL}}">Create one (mock sign-up)</a>.</div>{{end}}
<div class="small">Signing in to <b>{{.Req.ClientID}}</b>, returning to {{.Req.RedirectURI}}. The same username signs in as the same person again.</div>{{end}}
{{template "bottom" .}}`)

var signupPage = pageWith("signup", authFields+`{{template "top" "sign-up"}}
{{if .Error}}<div class="err">{{.Error}}</div>{{end}}
{{if .Done}}<div class="ok">{{.Done}}</div>{{else}}<form method="post" action="/signup">
{{if .Req.ClientID}}{{template "authfields" .}}{{end}}
<label for="username">username</label><input id="username" name="username" value="{{.Username}}" autocomplete="username" autofocus required aria-describedby="{{if .UsernameError}}username-error {{end}}username-hint"{{if .UsernameError}} aria-invalid="true"{{end}}>
{{if .UsernameError}}<div class="ferr" id="username-error" role="alert">{{.UsernameError}}</div>{{end}}
<div class="hint" id="username-hint">Letters, digits, '.', '_' and '-'; start with a letter or digit. An email works too: the part before '@' becomes the username.</div>
<label for="email">email</label><input id="email" name="email" type="email" value="{{.Email}}" autocomplete="email" aria-describedby="email-hint">
<div class="hint" id="email-hint">You can leave it empty when the username box holds your email.</div>
<label for="given_name">first name (optional)</label><input id="given_name" name="given_name" value="{{.GivenName}}" autocomplete="given-name" maxlength="64">
<label for="family_name">last name (optional)</label><input id="family_name" name="family_name" value="{{.FamilyName}}" autocomplete="family-name" maxlength="64">
<label for="password">password (8 to 72 characters)</label><input id="password" name="password" type="password" autocomplete="new-password" minlength="8" maxlength="72" required>
<button type="submit">create the account (mock){{if .Req.ClientID}} and sign in{{end}}</button>
</form>
<div class="small">A new account belongs to no organization: create one, or redeem an invitation, once signed in.</div>{{end}}
{{template "bottom" .}}`)

var devicePage = pageWith("device", `{{template "top" "device authorization grant (RFC 8628)"}}
{{if .Error}}<div class="err">{{.Error}}</div>{{end}}
{{if .Done}}<div class="ok">{{.Done}}</div>{{else}}<form method="post" action="/device">
<label for="user_code">code shown on your device</label><input id="user_code" name="user_code" value="{{.UserCode}}" autocomplete="off" required>
<label for="username">username or email</label><input id="username" name="username" value="{{.Username}}" autocomplete="username" autofocus>
<label for="password">password</label><input id="password" name="password" type="password" autocomplete="current-password">
<button type="submit" name="action" value="approve">sign in the device (mock)</button>
<button type="submit" name="action" value="deny" class="deny">deny</button>
</form>
{{if .SignupURL}}<div class="small">No account? <a href="{{.SignupURL}}">Create one (mock sign-up)</a>, then come back with the code.</div>{{end}}
<div class="small">A command-line client asked to sign in. Approve only a code you started; the same username signs in as the same person again.</div>{{end}}
{{template "bottom" .}}`)
