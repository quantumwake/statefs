// account.go is the accounts model (RFC-0031) as a client sees it: a
// person who signs in through an identity provider is an ACCOUNT, and an
// account acts only inside an organization (a tenant) it holds a seat in.
//
// In plain words: after a sign-in, a tool asks the directory for the
// person's account (EnsureAccount, which creates it on first use where
// sign-up is open). The account lists its organizations. With one, the
// tool uses it; with several, the person picks one (PickOrg); with none,
// the person creates one (CreateOrg) or redeems an invitation
// (RedeemInvitation). The organization chosen becomes Credentials.Tenant,
// and every later exchange asks for it.
//
// Every /api/v1/account route takes the provider's id_token as the
// bearer (Credentials.IDToken, IDTokenCommand or IDTokenSource), never an
// acting token, and none mints a credential: an account with no seat
// reaches no data. InvitePerson is a tenant route and takes the acting
// token of an admin seat.
//
// A directory without accounts (older than RFC-0031, or with accounts
// off) answers ErrNoAccounts. A tool then exchanges the id_token as it
// always did; ChooseTenants reads the seats from the exchange's "choose a
// tenant" answer.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// ErrNoAccounts is a directory that does not serve the account routes.
var ErrNoAccounts = errors.New("this directory has no accounts")

// DirectoryError is a refusal from an account or tenant route, with the
// directory's machine code ("no_seat", "slug_taken", ...). Signup is the
// sign-up policy a signup_closed refusal names ("invite" or "closed").
type DirectoryError struct {
	Status  int
	Code    string
	Message string
	Signup  string
}

func (e *DirectoryError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("directory answered HTTP %d: %s", e.Status, e.Message)
	}

	return fmt.Sprintf("directory answered HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

// DirectoryCode is err's directory code, "" when err is not a refusal.
func DirectoryCode(err error) string {
	var de *DirectoryError
	if errors.As(err, &de) {
		return de.Code
	}

	return ""
}

// DirectorySignup is the sign-up policy err's refusal names, "" when err
// is not a refusal or names none.
func DirectorySignup(err error) string {
	var de *DirectoryError
	if errors.As(err, &de) {
		return de.Signup
	}

	return ""
}

// Org is one organization (tenant) an account can act in.
type Org struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
	IsAdmin     bool   `json:"is_admin"`
	CreatedByMe bool   `json:"created_by_me"`
	// Mapped is a seat the identity provider's claims give (the
	// scope-seated model), not one the account holds itself.
	Mapped bool `json:"-"`
}

// Account is the directory's view of the signed-in person.
type Account struct {
	Issuer        string   `json:"issuer"`
	Email         string   `json:"email"`
	Signup        string   `json:"signup"`
	Exists        bool     `json:"exists"`
	Username      string   `json:"username"`
	Tenants       []Org    `json:"tenants"`
	MappedTenants []string `json:"mapped_tenants"`
	CanCreate     bool     `json:"can_create"`
	Quota         struct {
		Used  int `json:"used"`
		Limit int `json:"limit"`
	} `json:"quota"`
}

// Orgs is every organization the account may act in: its own seats, then
// the provider-mapped ones it does not already hold, sorted by slug.
func (a Account) Orgs() []Org {
	out := append([]Org{}, a.Tenants...)
	for _, slug := range a.MappedTenants {
		if slices.ContainsFunc(out, func(o Org) bool { return o.Slug == slug }) {
			continue
		}

		out = append(out, Org{Slug: slug, Mapped: true})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}

// Slugs is the slugs of orgs, in order.
func Slugs(orgs []Org) []string {
	out := make([]string, 0, len(orgs))
	for _, o := range orgs {
		out = append(out, o.Slug)
	}

	return out
}

// Pick is what PickOrg decided.
type Pick int

const (
	// PickNone: the account holds no organization yet.
	PickNone Pick = iota
	// PickOne: the slug PickOrg answered.
	PickOne
	// PickAsk: several organizations and nothing chose one.
	PickAsk
)

// PickOrg chooses among slugs: the one asked for (it must be one of them),
// else current when it is one of them, else the only one. Several and
// none chosen is PickAsk; none at all is PickNone.
func PickOrg(slugs []string, asked, current string) (string, Pick, error) {
	if asked != "" && !slices.Contains(slugs, asked) {
		return "", PickNone, fmt.Errorf("this account holds no seat in organization %q (%s)", asked, orgsPhrase(slugs))
	}

	if asked != "" {
		return asked, PickOne, nil
	}

	if len(slugs) == 0 {
		return "", PickNone, nil
	}

	if current != "" && slices.Contains(slugs, current) {
		return current, PickOne, nil
	}

	if len(slugs) == 1 {
		return slugs[0], PickOne, nil
	}

	return "", PickAsk, nil
}

func orgsPhrase(slugs []string) string {
	if len(slugs) == 0 {
		return "it holds none"
	}

	return "its organizations: " + strings.Join(slugs, ", ")
}

// accountBodyCap bounds what an account route may answer.
const accountBodyCap = 1 << 20

// EnsureAccount is POST /api/v1/account: the signed-in person's account,
// created on first use where sign-up is open.
func (c *Client) EnsureAccount(ctx context.Context) (Account, error) {
	var a Account
	err := c.accountCall(ctx, http.MethodPost, "/api/v1/account", nil, &a)
	return a, err
}

// ReadAccount is GET /api/v1/account: the account as it is, never created.
func (c *Client) ReadAccount(ctx context.Context) (Account, error) {
	var a Account
	err := c.accountCall(ctx, http.MethodGet, "/api/v1/account", nil, &a)
	return a, err
}

// CreateOrg is POST /api/v1/account/tenants: a new organization with the
// account as its admin. slug "" lets the directory make one from the name.
func (c *Client) CreateOrg(ctx context.Context, displayName, slug string) (Org, error) {
	body := map[string]string{"display_name": displayName}
	if slug != "" {
		body["slug"] = slug
	}

	var out struct {
		Tenant Org `json:"tenant"`
	}
	err := c.accountCall(ctx, http.MethodPost, "/api/v1/account/tenants", body, &out)
	return out.Tenant, err
}

// RedeemInvitation is POST /api/v1/account/invitations/redeem: a seat in
// the invitation's organization.
func (c *Client) RedeemInvitation(ctx context.Context, code string) (Org, error) {
	var out struct {
		Tenant Org `json:"tenant"`
	}
	err := c.accountCall(ctx, http.MethodPost, "/api/v1/account/invitations/redeem", map[string]string{"token": code}, &out)
	return out.Tenant, err
}

// PersonInvitation is one minted invitation. Code is the secret; it is
// shown once.
type PersonInvitation struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	IsAdmin   bool   `json:"is_admin"`
	UsesLeft  int    `json:"uses_left"`
	ExpiresAt string `json:"expires_at"`
	Code      string `json:"-"`
}

// InvitePerson is POST /api/v1/tenant/person-invitations in the tenant
// Credentials.Tenant names, as its admin seat (an acting token). email ""
// lets anyone with the code redeem it; uses 0 is the directory's default.
func (c *Client) InvitePerson(ctx context.Context, email string, admin bool, uses int) (PersonInvitation, error) {
	tok, err := c.ActingToken(ctx)
	if err != nil {
		return PersonInvitation{}, err
	}

	body := map[string]any{"admin": admin}
	if email != "" {
		body["email"] = email
	}

	if uses > 0 {
		body["uses"] = uses
	}

	var out struct {
		Invitation PersonInvitation `json:"invitation"`
		Token      string           `json:"token"`
	}
	if err := c.directoryCall(ctx, http.MethodPost, "/api/v1/tenant/person-invitations", tok, body, &out); err != nil {
		return PersonInvitation{}, err
	}

	inv := out.Invitation
	inv.Code = out.Token
	return inv, nil
}

// accountCall sends one account route with a current id_token as the
// bearer.
func (c *Client) accountCall(ctx context.Context, method, path string, body, out any) error {
	if !c.Credentials.usesIDToken() {
		return errors.New("client: the account routes need an identity provider sign-in (an id_token)")
	}

	token, err := c.Credentials.idToken(ctx)
	if err != nil {
		return err
	}

	return c.directoryCall(ctx, method, path, token, body, out)
}

// directoryCall sends one JSON request to the directory with bearer. A
// route the directory does not serve is ErrNoAccounts; any other refusal
// is a *DirectoryError.
func (c *Client) directoryCall(ctx context.Context, method, path, bearer string, body, out any) error {
	if c.Directory == "" {
		return errors.New("client: no directory URL configured")
	}

	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}

		rd = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.Directory+path, rd)
	if err != nil {
		return err
	}

	req.Header.Set("Authorization", "Bearer "+bearer)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}

	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, accountBodyCap))
	if err != nil {
		return err
	}

	if resp.StatusCode >= 300 {
		return refusal(resp.StatusCode, raw)
	}

	if out == nil || len(raw) == 0 {
		return nil
	}

	return json.Unmarshal(raw, out)
}

// refusal reads a directory refusal. A 404 or 405 with no code is a route
// the directory does not have; 503 accounts_disabled is accounts off.
func refusal(status int, raw []byte) error {
	var e struct {
		Error  string `json:"error"`
		Code   string `json:"code"`
		Signup string `json:"signup"`
	}
	_ = json.Unmarshal(raw, &e)

	noRoute := (status == http.StatusNotFound || status == http.StatusMethodNotAllowed) && e.Code == ""
	if noRoute || e.Code == "accounts_disabled" {
		return ErrNoAccounts
	}

	msg := e.Error
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
		if len(msg) > 200 {
			msg = msg[:200]
		}
	}

	return &DirectoryError{Status: status, Code: e.Code, Message: msg, Signup: e.Signup}
}

// ChooseTenants is the tenants a "choose a tenant" exchange refusal
// lists (the identity holds several seats and named none); nil for any
// other error.
func ChooseTenants(err error) []string {
	if err == nil {
		return nil
	}

	msg := err.Error()
	i := strings.Index(msg, "{")
	if !strings.Contains(msg, "choose a tenant") || i < 0 {
		return nil
	}

	var body struct {
		Memberships []string `json:"memberships"`
	}
	if json.Unmarshal([]byte(msg[i:]), &body) != nil {
		return nil
	}

	return body.Memberships
}

// inviteCodeShape is an invitation code: letters, digits, "_" and "-".
var inviteCodeShape = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ParseInvitation answers the code in a pasted invitation link or code,
// the way the console reads one: the part after '#' in a link, or the
// text itself. A link with no '#<code>' (cut off when copied) is refused.
func ParseInvitation(text string) (string, error) {
	t := strings.TrimSpace(text)
	code := t
	if i := strings.LastIndex(t, "#"); i >= 0 {
		code = strings.TrimSpace(t[i+1:])
	}

	isLink := strings.Contains(t, "://") || strings.Contains(t, "/")
	if isLink && !strings.Contains(t, "#") {
		return "", errors.New("that link holds no invitation code (it ends at #<code>; copy the whole link)")
	}

	if code == "" || !inviteCodeShape.MatchString(code) {
		return "", errors.New("not an invitation link or code")
	}

	return code, nil
}
