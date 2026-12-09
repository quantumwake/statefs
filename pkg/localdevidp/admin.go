// admin.go is the admin page at /admin: a person running the provider on
// their kind cluster or laptop sees and manages its users there, sees what
// it issued, exports the users as a seed file and resets to the seed.
//
// It exists only when the binary is started with -dev-admin and an admin
// password (IdP.Admin non-nil); otherwise every /admin path is 404. It is
// LOCAL DEVELOPMENT ONLY, like the rest of the provider, and the binary
// warns so at start-up.
//
// Protection, in order:
//
//   - HTTP Basic authentication on every /admin path, the page itself
//     included: Admin.Username (default "admin") and Admin.Password, both
//     compared in constant time over their SHA-256. The kind chart
//     generates the password into a Secret and keeps it.
//   - A change (any method but GET) also needs the header
//     X-Localdev-Idp-Admin: 1. A browser sends Basic credentials it has
//     cached with a cross-site form post too; a custom header it will not
//     send cross-site without a CORS preflight, which /admin never answers.
//   - The page's Content-Security-Policy allows its own scripts only.
//
// What it shows: the users (store.go) with the claims a sign-in would put
// in their id_token, and the activity log (activity.go), which holds
// DECODED claims, never a token. One switch, Admin.AllowTokens
// (-admin-tokens), adds a "test id_token" for a user: a signed token,
// shown once, for a script or the Python client's id_token_command. Off,
// that route is 404.
//
// Where changes live: in the user store, the -db SQLite file (or
// ":memory:"). The seed is written over its own users on every start, so
// a change to a seed user lasts until the next start, and a reset brings
// back exactly the seed. The export (GET /admin/api/export) is the seed
// file format with each password as its bcrypt hash (password_hash), so
// it can be pasted back as a seed without anyone knowing the passwords.
//
// The routes (JSON unless said otherwise):
//
//	GET    /admin/                         the page (index.html and its assets)
//	GET    /admin/api/info                 issuer, clients, switches, where users are stored
//	GET    /admin/api/users                every user, with the claims a sign-in carries
//	POST   /admin/api/users                add a user (password required)
//	PUT    /admin/api/users/{username}     change a user ("" password keeps it)
//	DELETE /admin/api/users/{username}     remove a user
//	POST   /admin/api/users/{username}/token  a test id_token (only with AllowTokens; ?format=raw: the token as text)
//	GET    /admin/api/activity             recent sign-ins and refusals, newest first
//	DELETE /admin/api/activity             empty the activity log
//	GET    /admin/api/export               the users as seed.json (an attachment)
//	POST   /admin/api/reset                remove every user, then write the seed again
package localdevidp

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// AdminHeader is the header (value "1") every admin change must carry.
const AdminHeader = "X-Localdev-Idp-Admin"

// DefaultAdminUsername is the admin page's Basic-auth username when none
// is configured.
const DefaultAdminUsername = "admin"

// maxAdminBody bounds a user posted to the admin API.
const maxAdminBody = 64 << 10

// maxAdminClaims bounds the extra claims one user may carry.
const maxAdminClaims = 64

// adminCSP is the admin page's policy: its own scripts only; inline styles
// (the component library sets style attributes); the console's fonts.
const adminCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; " +
	"font-src 'self' https://fonts.gstatic.com; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; " +
	"base-uri 'none'; form-action 'self'"

// Admin configures the admin page. A nil IdP.Admin serves none.
type Admin struct {
	Username string // the Basic-auth username; "" = DefaultAdminUsername
	Password string // the Basic-auth password; "" admits nobody

	// AllowTokens serves POST /admin/api/users/{username}/token, which
	// signs a test id_token for a user; off, it is 404.
	AllowTokens bool

	// Assets is the built page, index.html at its root (the binary embeds
	// it); nil serves a short page that says it was not built in.
	Assets fs.FS
}

func (a *Admin) username() string {
	if a.Username == "" {
		return DefaultAdminUsername
	}

	return a.Username
}

// mountAdmin adds the admin routes when IdP.Admin is set.
func (p *IdP) mountAdmin(mux *http.ServeMux) {
	if p.Admin == nil {
		return
	}

	mux.Handle("GET /admin", p.adminAuth(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusFound)
	}))
	mux.Handle("GET /admin/{path...}", p.adminAuth(p.handleAdminAsset))
	mux.Handle("GET /admin/api/info", p.adminAuth(p.handleAdminInfo))
	mux.Handle("GET /admin/api/users", p.adminAuth(p.handleAdminUsers))
	mux.Handle("POST /admin/api/users", p.adminAuth(p.handleAdminCreate))
	mux.Handle("PUT /admin/api/users/{username}", p.adminAuth(p.handleAdminUpdate))
	mux.Handle("DELETE /admin/api/users/{username}", p.adminAuth(p.handleAdminDelete))
	mux.Handle("POST /admin/api/users/{username}/token", p.adminAuth(p.handleAdminToken))
	mux.Handle("GET /admin/api/activity", p.adminAuth(p.handleAdminActivity))
	mux.Handle("DELETE /admin/api/activity", p.adminAuth(p.handleAdminClearActivity))
	mux.Handle("GET /admin/api/export", p.adminAuth(p.handleAdminExport))
	mux.Handle("POST /admin/api/reset", p.adminAuth(p.handleAdminReset))

	// Any other method on an /admin path: authenticated first, so the
	// mux's own 405 never answers someone without the password.
	mux.Handle("/admin", p.adminAuth(p.handleAdminNoMethod))
	mux.Handle("/admin/", p.adminAuth(p.handleAdminNoMethod))
}

func (p *IdP) handleAdminNoMethod(w http.ResponseWriter, _ *http.Request) {
	p.adminError(w, http.StatusMethodNotAllowed, "no such admin route for this method")
}

// pathUser is the username the path names, as the store keys it.
func pathUser(r *http.Request) string {
	return strings.ToLower(strings.TrimSpace(r.PathValue("username")))
}

// adminAuth answers 401 without the admin's credentials, and 403 for a
// change without AdminHeader; otherwise it runs h.
func (p *IdP) adminAuth(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Local-Development-Only", Banner)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !p.adminCredentialsOK(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="statefs-localdev-idp admin (MOCK, local development only)", charset="UTF-8"`)
			p.adminError(w, http.StatusUnauthorized, "the admin page needs its username and password")
			return
		}

		if r.Method != http.MethodGet && r.Header.Get(AdminHeader) != "1" {
			p.adminError(w, http.StatusForbidden, "a change needs the header "+AdminHeader+": 1 (the admin page sends it)")
			return
		}

		h(w, r)
	})
}

// adminCredentialsOK compares the request's Basic credentials with the
// admin's, in constant time over their hashes; no password admits nobody.
func (p *IdP) adminCredentialsOK(r *http.Request) bool {
	if p.Admin.Password == "" {
		return false
	}

	user, pass, ok := r.BasicAuth()
	if !ok {
		return false
	}

	gotU, wantU := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(p.Admin.username()))
	gotP, wantP := sha256.Sum256([]byte(pass)), sha256.Sum256([]byte(p.Admin.Password))
	userOK := subtle.ConstantTimeCompare(gotU[:], wantU[:])
	passOK := subtle.ConstantTimeCompare(gotP[:], wantP[:])
	return userOK&passOK == 1
}

func (p *IdP) adminError(w http.ResponseWriter, status int, msg string) {
	p.respond(w, status, map[string]any{"error": msg})
}

// noAssetsPage is served at /admin/ by a binary built without the page.
const noAssetsPage = `<!doctype html><meta charset="utf-8"><title>statefs-localdev-idp admin</title>
<p>This statefs-localdev-idp binary was built without its admin page. The API answers at /admin/api/.
Build it: <code>make devidp</code> (or <code>npm ci &amp;&amp; npm run build</code> in cmd/statefs-localdev-idp/adminui, then <code>go build -tags adminui ./cmd/statefs-localdev-idp</code>).</p>`

// handleAdminAsset serves the page: a file of Assets, or index.html for
// any other path (the page routes in the browser). /admin/api/... is never
// the page.
func (p *IdP) handleAdminAsset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("path")
	if name == "api" || strings.HasPrefix(name, "api/") {
		p.adminError(w, http.StatusNotFound, "no such admin route")
		return
	}

	w.Header().Set("Content-Security-Policy", adminCSP)
	if p.Admin.Assets == nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(noAssetsPage))
		return
	}

	if !assetFile(p.Admin.Assets, name) {
		name = "index.html"
	}

	http.ServeFileFS(w, r, p.Admin.Assets, name)
}

// assetFile answers whether name is a regular file of assets.
func assetFile(assets fs.FS, name string) bool {
	if name == "" || !fs.ValidPath(name) {
		return false
	}

	info, err := fs.Stat(assets, name)
	return err == nil && info.Mode().IsRegular()
}

// adminClient is one registered client, as /admin/api/info shows it.
type adminClient struct {
	ID           string   `json:"id"`
	Native       bool     `json:"native"`
	RedirectURIs []string `json:"redirect_uris"`
}

func (p *IdP) handleAdminInfo(w http.ResponseWriter, _ *http.Request) {
	p.flow.mu.Lock()
	clients := make([]adminClient, 0, len(p.flow.clients))
	for _, c := range p.flow.clients {
		clients = append(clients, adminClient{ID: c.ID, Native: c.Native, RedirectURIs: append([]string{}, c.RedirectURIs...)})
	}
	p.flow.mu.Unlock()
	sort.Slice(clients, func(i, j int) bool { return clients[i].ID < clients[j].ID })

	store := ""
	if p.Users != nil {
		store = p.Users.Path()
	}

	p.respond(w, http.StatusOK, map[string]any{
		"issuer": p.Issuer, "audience": p.Audience, "clients": clients,
		"allow_signup": p.AllowSignup, "allow_mint": p.AllowMint, "allow_tokens": p.Admin.AllowTokens,
		"login_scope": p.LoginScopeFor("{user}"), "login_ttl": p.loginTTL().String(),
		"store": store, "in_memory": store == ":memory:", "seed_users": p.seedNames(),
		"admin_user": p.Admin.username(), "max_activity": MaxActivity, "note": Banner,
	})
}

func (p *IdP) seedNames() []string {
	names := make([]string, 0, len(p.Seed))
	for k := range p.Seed {
		names = append(names, k)
	}

	sort.Strings(names)
	return names
}

// adminUser is one user as the admin API answers it: the row, plus the
// subject and scope a sign-in's id_token carries for it.
type adminUser struct {
	Username       string            `json:"username"`
	Email          string            `json:"email"`
	GivenName      string            `json:"given_name"`
	FamilyName     string            `json:"family_name"`
	Subject        string            `json:"subject"` // as stored; "" = derived from the username
	Sub            string            `json:"sub"`     // what the id_token says
	Firm           string            `json:"firm"`
	Scope          string            `json:"scope"`           // as stored; "" = the provider's default
	EffectiveScope string            `json:"effective_scope"` // what the id_token says
	Groups         []string          `json:"groups"`
	Claims         map[string]string `json:"claims"`
	Origin         string            `json:"origin"`
	CreatedAt      time.Time         `json:"created_at"`
	InSeed         bool              `json:"in_seed"` // the seed writes it again on every start
}

func (p *IdP) adminView(u User) adminUser {
	scope := u.Scope
	if scope == "" {
		scope = p.LoginScopeFor(u.Username)
	}

	claims := map[string]string{}
	for k, v := range u.Claims {
		claims[k] = v
	}

	delete(claims, "email") // a seed user's email travels in its claims; the email field is the one that counts
	_, seeded := p.Seed[u.Username]
	return adminUser{Username: u.Username, Email: u.Email, GivenName: u.GivenName, FamilyName: u.FamilyName,
		Subject: u.Subject, Sub: firstNonEmpty(u.Subject, StableSubject(u.Username)), Firm: u.Firm, Scope: u.Scope,
		EffectiveScope: scope, Groups: u.Groups, Claims: claims, Origin: u.Origin, CreatedAt: u.CreatedAt, InSeed: seeded}
}

// usersOrFail answers the store, or answers 503 and nil.
func (p *IdP) usersOrFail(w http.ResponseWriter) *Store {
	if p.Users == nil {
		p.adminError(w, http.StatusServiceUnavailable, errNoStore.Error())
	}

	return p.Users
}

func (p *IdP) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	store := p.usersOrFail(w)
	if store == nil {
		return
	}

	users, err := store.List(r.Context())
	if err != nil {
		p.adminError(w, http.StatusInternalServerError, "user store")
		return
	}

	out := make([]adminUser, 0, len(users))
	for _, u := range users {
		out = append(out, p.adminView(u))
	}

	p.respond(w, http.StatusOK, map[string]any{"users": out})
}

// adminUserInput is a user posted to the admin API.
type adminUserInput struct {
	Username   string            `json:"username"`
	Email      string            `json:"email"`
	Password   string            `json:"password"`
	GivenName  string            `json:"given_name"`
	FamilyName string            `json:"family_name"`
	Subject    string            `json:"subject"`
	Firm       string            `json:"firm"`
	Scope      string            `json:"scope"`
	Groups     []string          `json:"groups"`
	Claims     map[string]string `json:"claims"`
}

// loginSetClaims are the claims a sign-in sets from the row's own fields
// (loginClaims), so an extra claim may not name them either.
var loginSetClaims = map[string]bool{"email": true, "email_verified": true, "preferred_username": true, "given_name": true,
	"family_name": true, "name": true, "auth_time": true, "nonce": true, "azp": true}

// readUserInput decodes and checks a posted user.
func (p *IdP) readUserInput(r *http.Request) (adminUserInput, error) {
	var in adminUserInput
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxAdminBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return adminUserInput{}, fmt.Errorf("bad user JSON: %w", err)
	}

	if len(in.Claims) > maxAdminClaims {
		return adminUserInput{}, fmt.Errorf("at most %d extra claims", maxAdminClaims)
	}

	for k := range in.Claims {
		if k == "" || p.ReservedClaim(k) || loginSetClaims[k] {
			return adminUserInput{}, fmt.Errorf("claim %q is set by the provider itself (or empty)", k)
		}
	}

	return in, nil
}

// user answers in as a row; origin is the row's origin.
func (in adminUserInput) user(origin string) User {
	var groups []string
	for _, g := range in.Groups {
		if g = strings.TrimSpace(g); g != "" {
			groups = append(groups, g)
		}
	}

	return User{Username: in.Username, Email: in.Email, GivenName: in.GivenName, FamilyName: in.FamilyName,
		Subject: strings.TrimSpace(in.Subject), Firm: strings.TrimSpace(in.Firm), Scope: strings.Join(strings.Fields(in.Scope), " "),
		Groups: groups, Claims: in.Claims, Origin: origin}
}

// storeStatus answers the HTTP status of a store error.
func storeStatus(err error) int {
	switch {
	case errors.Is(err, ErrNoUser):
		return http.StatusNotFound
	case errors.Is(err, ErrUsernameTaken), errors.Is(err, ErrEmailTaken):
		return http.StatusConflict
	case errors.Is(err, ErrBadUsername), errors.Is(err, ErrBadEmail), errors.Is(err, ErrBadName),
		errors.Is(err, ErrPasswordPolicy), errors.Is(err, ErrBadHash):
		return http.StatusBadRequest
	}

	return http.StatusInternalServerError
}

// storeFailed answers a store error; a fault says only "user store".
func (p *IdP) storeFailed(w http.ResponseWriter, err error) {
	status := storeStatus(err)
	if status == http.StatusInternalServerError {
		p.adminError(w, status, "user store")
		return
	}

	p.adminError(w, status, err.Error())
}

// answerUser answers the row of username as an adminUser.
func (p *IdP) answerUser(ctx context.Context, w http.ResponseWriter, status int, username string) {
	u, err := p.Users.Get(ctx, username)
	if err != nil {
		p.storeFailed(w, err)
		return
	}

	p.respond(w, status, p.adminView(u))
}

func (p *IdP) handleAdminCreate(w http.ResponseWriter, r *http.Request) {
	store := p.usersOrFail(w)
	if store == nil {
		return
	}

	in, err := p.readUserInput(r)
	if err != nil {
		p.adminError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := store.Create(r.Context(), in.user(OriginAdmin), in.Password); err != nil {
		p.storeFailed(w, err)
		return
	}

	p.answerUser(r.Context(), w, http.StatusCreated, strings.ToLower(strings.TrimSpace(in.Username)))
}

// handleAdminUpdate changes the user the path names; the body's username
// is ignored (a user is not renamed: remove it and add another).
func (p *IdP) handleAdminUpdate(w http.ResponseWriter, r *http.Request) {
	store := p.usersOrFail(w)
	if store == nil {
		return
	}

	in, err := p.readUserInput(r)
	if err != nil {
		p.adminError(w, http.StatusBadRequest, err.Error())
		return
	}

	in.Username = pathUser(r)
	if err := store.Update(r.Context(), in.user(""), in.Password); err != nil {
		p.storeFailed(w, err)
		return
	}

	p.answerUser(r.Context(), w, http.StatusOK, in.Username)
}

func (p *IdP) handleAdminDelete(w http.ResponseWriter, r *http.Request) {
	store := p.usersOrFail(w)
	if store == nil {
		return
	}

	if err := store.Remove(r.Context(), pathUser(r)); err != nil {
		p.storeFailed(w, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleAdminToken signs a test id_token for a user, as a sign-in by the
// provider's own audience would (scope "openid", no refresh token). With
// ?format=raw it answers the token alone, as text: what a shell
// id_token_command prints.
func (p *IdP) handleAdminToken(w http.ResponseWriter, r *http.Request) {
	if !p.Admin.AllowTokens {
		p.adminError(w, http.StatusNotFound, "no test tokens here (the provider runs without -admin-tokens)")
		return
	}

	store := p.usersOrFail(w)
	if store == nil {
		return
	}

	u, err := store.Get(r.Context(), pathUser(r))
	if err != nil {
		p.storeFailed(w, err)
		return
	}

	l := login{grant: "admin", clientID: p.Audience, username: u.Username, scope: "openid", authTime: p.now()}
	ttl := p.loginTTL()
	token, err := p.Token(Spec{Claims: p.loginClaims(l, u), TTL: ttl})
	if err != nil {
		p.adminError(w, http.StatusInternalServerError, "mint failed")
		return
	}

	p.recordToken(l.grant, l.clientID, u.Username, token, false)
	if r.URL.Query().Get("format") == "raw" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(token + "\n"))
		return
	}

	p.respond(w, http.StatusOK, map[string]any{"id_token": token, "expires_in": int(ttl.Seconds()), "claims": decodeClaims(token), "note": Banner})
}

func (p *IdP) handleAdminActivity(w http.ResponseWriter, _ *http.Request) {
	p.respond(w, http.StatusOK, map[string]any{"entries": p.Activity()})
}

func (p *IdP) handleAdminClearActivity(w http.ResponseWriter, _ *http.Request) {
	p.activity.clear()
	w.WriteHeader(http.StatusNoContent)
}

// Export answers every user as a seed file: the seed format (LoadSeed),
// each password as its bcrypt hash, the email in claims.email.
func (p *IdP) Export(ctx context.Context) (map[string]SeedUser, error) {
	if p.Users == nil {
		return nil, errNoStore
	}

	users, hashes, err := p.Users.ListWithHashes(ctx)
	if err != nil {
		return nil, err
	}

	out := make(map[string]SeedUser, len(users))
	for _, u := range users {
		claims := map[string]string{}
		for k, v := range u.Claims {
			claims[k] = v
		}

		claims["email"] = u.Email
		out[u.Username] = SeedUser{User: u.Subject, Firm: u.Firm, Scope: u.Scope, Groups: u.Groups, Claims: claims,
			PasswordHash: hashes[u.Username], GivenName: u.GivenName, FamilyName: u.FamilyName}
	}

	return out, nil
}

func (p *IdP) handleAdminExport(w http.ResponseWriter, r *http.Request) {
	seed, err := p.Export(r.Context())
	if err != nil {
		p.adminError(w, http.StatusInternalServerError, "user store")
		return
	}

	body, err := json.MarshalIndent(seed, "", "  ")
	if err != nil {
		p.adminError(w, http.StatusInternalServerError, "encode")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="seed.json"`)
	_, _ = w.Write(append(body, '\n'))
}

// Reset removes every user and writes the seed again: the store as a
// fresh start with this seed leaves it.
func (p *IdP) Reset(ctx context.Context) error {
	if p.Users == nil {
		return errNoStore
	}

	if err := p.Users.RemoveAll(ctx); err != nil {
		return err
	}

	return SeedStore(ctx, p.Users, p.Seed, "")
}

func (p *IdP) handleAdminReset(w http.ResponseWriter, r *http.Request) {
	if err := p.Reset(r.Context()); err != nil {
		p.adminError(w, http.StatusInternalServerError, "reset failed: user store (see the provider's log)")
		fmt.Fprintln(os.Stderr, "statefs-localdev-idp: admin reset:", err)
		return
	}

	n, _ := p.Users.Count(r.Context())
	p.respond(w, http.StatusOK, map[string]any{"users": n, "seed_users": p.seedNames()})
}
