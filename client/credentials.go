// Credentials (RFC-0011 §12.2/§12.4): the SDK holds ONE authenticator —
// a token from your identity provider, an api key, a person's password, or
// an identity file whose private key never leaves this machine — and
// exchanges it at the directory for short-lived per-tenant ACTING TOKENS,
// refreshed invisibly before expiry. No refresh tokens: re-exchange IS the
// refresh.
//
// An identity provider token is the one authenticator that is not
// durable: the directory caps the acting token at that token's own expiry,
// so each refresh needs a fresh one. IDTokenCommand is how a long-running
// client gets one: the command runs on every exchange and prints a current
// token (your SSO tool, a cloud CLI, or statefs-localdev-idp -mint for
// local development). IDTokenSource is the same in process: a Go value
// that answers a current token (pkg/oidcauth's Client is one), with no
// shell, so it also works on Windows.
//
// Resolution ladder (boto3-style; first hit wins):
//  1. explicit fields on the Client (IDToken / IDTokenSource /
//     IDTokenCommand / APIKey / Username+Password / KeyFile)
//  2. environment: STATEFS_ID_TOKEN | STATEFS_ID_TOKEN_COMMAND |
//     STATEFS_API_KEY | STATEFS_KEY_FILE | STATEFS_PRIVATE_KEY (inline
//     identity-file JSON for CI), plus STATEFS_TENANT
//  3. the default identity file, ~/.statefs/identity
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/quantumwake/statefs/pkg/assertion"
	"github.com/quantumwake/statefs/pkg/identityfile"
)

// Credentials is the durable authenticator the client exchanges. Zero
// value = none (operator/dev flows: cluster token only, no tickets).
type Credentials struct {
	IDToken        string        // a token from your identity provider (OIDC JWT)
	IDTokenSource  IDTokenSource // answers a current identity provider token in process; asked on every exchange
	IDTokenCommand string        // a shell command that prints a current identity provider token; run on every exchange
	APIKey         string
	Username       string
	Password       string
	KeyFile        string             // path to an identity file
	Identity       *identityfile.File // an already-loaded identity (inline env form)
	Tenant         string             // acting tenant; a password or a key signs in only to the tenant where it was made
}

// Configured answers whether any authenticator is present.
func (c Credentials) Configured() bool {
	return c.usesIDToken() || c.APIKey != "" || (c.Username != "" && c.Password != "") || c.KeyFile != "" || c.Identity != nil
}

// CredentialsFromEnv resolves rungs 2 and 3 of the ladder.
func CredentialsFromEnv() Credentials {
	c := Credentials{
		IDToken:        os.Getenv("STATEFS_ID_TOKEN"),
		IDTokenCommand: os.Getenv("STATEFS_ID_TOKEN_COMMAND"),
		APIKey:         os.Getenv("STATEFS_API_KEY"),
		KeyFile:        os.Getenv("STATEFS_KEY_FILE"),
		Tenant:         os.Getenv("STATEFS_TENANT"),
	}
	if inline := os.Getenv("STATEFS_PRIVATE_KEY"); inline != "" {
		if f, err := identityfile.Parse(inline); err == nil {
			c.Identity = &f
		}
	}

	if c.Configured() {
		return c
	}

	if _, err := os.Stat(identityfile.DefaultPath()); err == nil {
		c.KeyFile = identityfile.DefaultPath()
	}

	return c
}

// actingToken is the cached exchange result.
type actingToken struct {
	mu    sync.Mutex
	token string
	exp   time.Time
}

// bearer answers the credential to put on Authorization: a pre-issued
// Bearer as-is, else a live acting token (exchanging as needed), else
// "" (no customer credential configured).
func (c *Client) bearer(ctx context.Context) (string, error) {
	if c.Bearer != "" {
		return c.Bearer, nil
	}

	if !c.Credentials.Configured() {
		return "", nil
	}

	c.acting.mu.Lock()
	defer c.acting.mu.Unlock()
	if c.acting.token != "" && time.Now().Before(c.acting.exp.Add(-30*time.Second)) {
		return c.acting.token, nil
	}

	token, exp, err := c.exchange(ctx)
	if err != nil {
		return "", err
	}

	// Round(0) strips Go's MONOTONIC clock reading, so every later
	// time.Now().Before(exp - 30s) is decided on WALL-CLOCK time.
	//
	// It matters because the directory judges a token's expiry on wall
	// time, and on macOS the monotonic clock does not advance while the
	// machine sleeps. With the monotonic reading kept, a laptop that slept
	// past a token's lifetime woke believing the token still had minutes
	// left, sent it, and got 401 — confirmed 2026-09-15: a DarkWake at
	// 17:18:07Z, then three parley waits on that machine failing on
	// route lookups within seconds. Tickets were already safe: their
	// expiry comes from time.Unix(exp, 0), which carries no monotonic
	// reading.
	c.acting.token, c.acting.exp = token, exp.Round(0)
	return token, nil
}

// dropBearer forgets the acting token (a 401 mid-TTL — revoked seat).
func (c *Client) dropBearer() {
	c.acting.mu.Lock()
	c.acting.token = ""
	c.acting.mu.Unlock()
}

// DropToken forgets the sign-in token this client keeps, so the next call
// signs in again and starts with a token that has its full life. Use it
// before a long Export: the query service reads the rows with the token of
// the call, and one that ends before the rows are read fails the export.
// The grant tickets of each namespace stay, and a call that is
// already running keeps the token it was sent with.
//
// A client with a pre-issued Bearer keeps it: there is nothing to exchange
// for another one, and DropToken does nothing. It is safe to call from
// several goroutines.
func (c *Client) DropToken() { c.dropBearer() }

// exchange presents the durable credential at /auth/token. Caller holds
// acting.mu.
func (c *Client) exchange(ctx context.Context) (string, time.Time, error) {
	if c.Directory == "" {
		return "", time.Time{}, errors.New("client: no directory URL configured")
	}

	body, err := c.exchangeBody(ctx)
	if err != nil {
		return "", time.Time{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Directory+"/auth/token", strings.NewReader(string(body)))
	if err != nil {
		return "", time.Time{}, err
	}

	req.Header.Set("Content-Type", "application/json")
	resp, err := c.sendProof(req)
	if err != nil {
		return "", time.Time{}, err
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		// A directory that is older than the exchange has no such route, and
		// takes the key itself as the bearer. The key is for this request only
		// (a zero expiry): a wrong turn in front of a directory can give the
		// same answer, so the next request asks again. A directory with its
		// identity turned off answers 503, which is an error like any other.
		if resp.StatusCode == http.StatusNotFound && strings.TrimSpace(string(msg)) == noRouteText &&
			c.Credentials.APIKey != "" && !c.Credentials.usesIDToken() {
			return c.Credentials.APIKey, time.Time{}, nil
		}

		return "", time.Time{}, fmt.Errorf("token exchange: HTTP %d: %s", resp.StatusCode, Printable(strings.TrimSpace(string(msg))))
	}

	var out struct {
		Token     string `json:"token"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", time.Time{}, err
	}

	return out.Token, time.Now().Add(time.Duration(out.ExpiresIn) * time.Second), nil
}

// exchangeBody renders the authenticator in precedence order: identity
// provider token → identity file (signed assertion) → api key → password.
func (c *Client) exchangeBody(ctx context.Context) ([]byte, error) {
	body := map[string]string{}
	if c.Credentials.Tenant != "" {
		body["tenant"] = c.Credentials.Tenant
	}

	switch {
	case c.Credentials.usesIDToken():
		token, err := c.Credentials.idToken(ctx)
		if err != nil {
			return nil, err
		}

		body["id_token"] = token
	case c.Credentials.Identity != nil || c.Credentials.KeyFile != "":
		f := c.Credentials.Identity
		if f == nil {
			loaded, err := identityfile.Read(c.Credentials.KeyFile)
			if err != nil {
				return nil, err
			}

			f = &loaded
		}

		priv, err := f.Private()
		if err != nil {
			return nil, err
		}

		body["assertion"] = assertion.Sign(priv, f.Username, time.Now())
	case c.Credentials.APIKey != "":
		body["api_key"] = c.Credentials.APIKey
	case c.Credentials.Username != "":
		body["username"], body["password"] = c.Credentials.Username, c.Credentials.Password
	default:
		return nil, errors.New("client: no credentials configured")
	}

	return json.Marshal(body)
}

// Whoami presents the durable credential once and answers the seat it
// opens: the acting claims (sub, tenant, kind, is_admin, caps) and the
// tenants this credential signs in to. Nothing is cached — it is the
// `whoami` verb, not a request path.
func (c *Client) Whoami(ctx context.Context) (Whoami, error) {
	if c.Directory == "" {
		return Whoami{}, errors.New("client: no directory URL configured")
	}

	body, err := c.exchangeBody(ctx)
	if err != nil {
		return Whoami{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Directory+"/auth/token", strings.NewReader(string(body)))
	if err != nil {
		return Whoami{}, err
	}

	req.Header.Set("Content-Type", "application/json")
	resp, err := c.sendProof(req)
	if err != nil {
		return Whoami{}, err
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return Whoami{}, fmt.Errorf("token exchange: HTTP %d: %s", resp.StatusCode, Printable(strings.TrimSpace(string(msg))))
	}

	var out Whoami
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return Whoami{}, err
	}

	return out, nil
}

// idTokenCommandTimeout bounds one run of IDTokenCommand; a sign-in tool
// that needs a person (a browser prompt) should be run once beforehand and
// cache its token, so the command itself answers quickly.
const idTokenCommandTimeout = 30 * time.Second

// idTokenMaxBytes caps what IDTokenCommand may print; a JWT is a few KiB.
const idTokenMaxBytes = 64 << 10

// idTokenWaitDelay is how long Wait may linger after the command (or the
// timeout) for children that still hold its output.
var idTokenWaitDelay = 2 * time.Second

// IDTokenSource answers a current id_token from the identity provider,
// in process. It is asked on every exchange, so it refreshes the token
// itself (pkg/oidcauth's Client does, under a lock shared with every other
// process). It must never prompt: a long-running client has nobody at the
// keyboard. An error must never carry the token.
//
// A source may also have a CacheKey() string method: a stable name for
// the sign-in it answers for, so the ticket cache (cache.go) can be
// shared across processes. Without one, the cache is scoped to this
// source value.
type IDTokenSource interface {
	IDToken(ctx context.Context) (string, error)
}

// usesIDToken answers whether an identity provider token is configured.
func (c Credentials) usesIDToken() bool {
	return c.IDToken != "" || c.IDTokenSource != nil || c.IDTokenCommand != ""
}

// idToken answers the identity provider token: IDToken as given, else
// IDTokenSource's answer, else one fresh run of IDTokenCommand. All pass
// the same checks, and the token itself never appears in an error.
func (c Credentials) idToken(ctx context.Context) (string, error) {
	if c.IDToken != "" {
		return checkIDToken(c.IDToken, "STATEFS_ID_TOKEN / IDToken")
	}

	if c.IDTokenSource != nil {
		token, err := c.IDTokenSource.IDToken(ctx)
		if err != nil {
			return "", fmt.Errorf("client: id token source: %w", err)
		}

		return checkIDToken(token, "the id token source's answer")
	}

	ctx, cancel := context.WithTimeout(ctx, idTokenCommandTimeout)
	defer cancel()

	stdout := &limitedWriter{n: idTokenMaxBytes}
	stderr := &limitedWriter{n: 1 << 10}
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", c.IDTokenCommand)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// CommandContext kills only the shell; a child still holding stdout
	// would keep Wait blocked for as long as it lives. WaitDelay closes the
	// pipes and returns shortly after, so the timeout is a real bound.
	cmd.WaitDelay = idTokenWaitDelay
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		return "", errors.New("client: id token command left a background process holding its output")
	}

	if ctx.Err() != nil {
		return "", fmt.Errorf("client: id token command did not finish within %s", idTokenCommandTimeout)
	}

	if err != nil {
		return "", fmt.Errorf("client: id token command failed: %v: %s", err, strings.TrimSpace(stderr.buf.String()))
	}

	if stdout.overflowed {
		return "", errors.New("client: id token command printed more than a token")
	}

	return checkIDToken(stdout.buf.String(), "the id token command's output")
}

// checkIDToken trims the token and refuses an empty one or one with inner
// whitespace (two tokens, or a message instead of a token).
func checkIDToken(raw, from string) (string, error) {
	token := strings.TrimSpace(raw)
	if token == "" {
		return "", fmt.Errorf("client: %s is empty", from)
	}

	if strings.ContainsAny(token, " \t\r\n") {
		return "", fmt.Errorf("client: %s must be exactly one token", from)
	}

	return token, nil
}

// limitedWriter keeps the first n bytes, drops the rest, and remembers
// that it did, so a runaway command can't grow the client's memory.
type limitedWriter struct {
	buf        bytes.Buffer
	n          int
	overflowed bool
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	keep := p
	if len(keep) > l.n {
		keep = keep[:l.n]
		l.overflowed = true
	}

	l.n -= len(keep)
	l.buf.Write(keep)
	return len(p), nil
}

// Whoami is the exchange's answer minus the token.
type Whoami struct {
	Tenant      string         `json:"tenant"`
	Memberships []string       `json:"memberships"`
	Claims      map[string]any `json:"claims"`
	ExpiresIn   int            `json:"expires_in"`
}

// RegisterPublicKey adds a public-key authenticator to the ACTING
// identity (self-service: a member may add their own key; an admin may
// name another username). The client's own credential authorizes it —
// this is how a password login becomes a keypair (RFC-0014 §4).
func (c *Client) RegisterPublicKey(ctx context.Context, username, publicKey, alg, label string, caps []string) (map[string]any, error) {
	if publicKey == "" {
		return nil, errors.New("client: register needs a public key")
	}

	body := map[string]any{"kind": "public_key", "public_key": publicKey, "alg": alg, "label": label}
	if username != "" {
		body["username"] = username
	}

	if caps != nil {
		body["caps"] = caps
	}

	var out map[string]any
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/tenant/authenticators", body, &out); err != nil {
		return nil, err
	}

	return out, nil
}
