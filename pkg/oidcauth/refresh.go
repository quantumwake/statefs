package oidcauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"time"
)

// IDToken answers a current id_token for this context, never prompting.
//
// While the cached token has more than RefreshSkew left it is returned
// with no network call. Otherwise IDToken takes the exclusive lock on
// tokens/.lock, reads the store again (another process may have refreshed
// while this one waited), and only then trades the refresh token. A
// rotating provider hands back a new refresh token, which is stored before
// the lock is released, so no two processes ever present the same one.
//
// invalid_grant (the refresh token expired, was revoked, or was already
// used) clears the store and answers an error wrapping ErrSignInRequired.
func (c *Client) IDToken(ctx context.Context) (string, error) {
	t, err := c.loadMine()
	if err != nil {
		return "", err
	}

	if t.fresh(c.now(), RefreshSkew) {
		return t.IDToken, nil
	}

	return c.refreshLocked(ctx)
}

// Refresh timing, all inside the statefs client's 30 s bound on the
// command (RunIDToken's own deadline is IDTokenTimeout, 25 s):
//
//   - minRefreshBudget: the refresh POST is not started with less than
//     this left on the caller's context; the answer is ErrBusy instead.
//   - refreshPOSTTimeout: once sent, the POST and the save of its answer
//     run under context.WithoutCancel with this fixed bound. A provider
//     that rotates refresh tokens has spent the old one the moment it
//     answers; cancelling before the new one is saved would lose it, and
//     every process on the machine would then trip reuse detection.
//
// A POST started with minRefreshBudget left ends within that budget, so
// the command still finishes inside its deadline.
const (
	minRefreshBudget   = 6 * time.Second
	refreshPOSTTimeout = 6 * time.Second
)

// ErrBusy is a refresh not attempted because too little time was left
// after waiting for the lock: retry. Nothing was sent and nothing spent.
var ErrBusy = errors.New("oidcauth: busy (the refresh lock was held too long); retry")

// refreshLocked is the slow path of IDToken, under the refresh lock.
func (c *Client) refreshLocked(ctx context.Context) (string, error) {
	lock, err := c.lock(ctx)
	if err != nil {
		return "", err
	}
	defer lock.Close()

	t, err := c.loadMine()
	if err != nil {
		return "", err
	}

	if t.fresh(c.now(), RefreshSkew) {
		return t.IDToken, nil // a peer refreshed while this one waited
	}

	if t.RefreshToken == "" {
		return "", fmt.Errorf("%w: the id_token expired and the provider issued no refresh token", ErrSignInRequired)
	}

	issuer, tokenEndpoint := t.Issuer, t.TokenEndpoint
	if tokenEndpoint == "" {
		p, err := c.discover(ctx)
		if err != nil {
			return "", err
		}

		issuer, tokenEndpoint = p.Issuer, p.TokenEndpoint
		t.TokenEndpoint = tokenEndpoint
	}

	if err := enoughBudget(ctx); err != nil {
		return "", err
	}

	postCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshPOSTTimeout)
	defer cancel()

	var tr tokenResponse
	err = c.postForm(postCtx, tokenEndpoint, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {t.RefreshToken},
		"client_id":     {c.cfg.ClientID},
	}, &tr)

	var te *TokenError
	if errors.As(err, &te) && te.Code == "invalid_grant" {
		return c.refused(t.RefreshToken)
	}

	if err != nil {
		return "", err
	}

	return c.storeRefreshed(issuer, t, tr)
}

// enoughBudget refuses to start the refresh POST on a context that ends
// within minRefreshBudget (or has ended).
func enoughBudget(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %v", ErrBusy, err)
	}

	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < minRefreshBudget {
		return ErrBusy
	}

	return nil
}

// refused handles invalid_grant for the refresh token presented. The store
// is cleared only if it still holds that token: a sign-in written since
// (by a writer that did not take the lock) is left alone, and returned
// when it is fresh.
func (c *Client) refused(presented string) (string, error) {
	now, err := c.store.load()
	if err == nil && now.RefreshToken != presented {
		if sameIssuer(now.Issuer, c.cfg.Issuer) && now.ClientID == c.cfg.ClientID && now.fresh(c.now(), RefreshSkew) {
			return now.IDToken, nil
		}

		return "", errors.New("oidcauth: the stored sign-in changed during the refresh; retry")
	}

	if cerr := c.store.clear(); cerr != nil {
		return "", cerr
	}

	return "", fmt.Errorf("%w: the provider refused this sign-in (invalid_grant: it expired or was revoked, or the provider no longer knows it, as a restarted dev provider does)", ErrSignInRequired)
}

// storeRefreshed checks the refreshed id_token against the sign-in it
// continues (same iss, sub and client; a nonce only if it is the original,
// OpenID Connect Core §12.2) and stores it with the rotated refresh token.
func (c *Client) storeRefreshed(issuer string, old tokens, tr tokenResponse) (string, error) {
	// Keep a rotated refresh token even when the rest fails: the old one is
	// spent, and presenting it again would trip reuse detection.
	if tr.RefreshToken != "" {
		old.RefreshToken = tr.RefreshToken
	}

	if tr.IDToken == "" {
		if err := c.store.save(old); err != nil {
			return "", err
		}

		return "", errors.New("oidcauth: the provider's refresh answer carried no id_token")
	}

	cl, err := checkClaims(tr.IDToken, expectation{issuer: issuer, clientID: c.cfg.ClientID, subject: old.Subject, now: c.now()})
	if err == nil && cl.Nonce != "" && cl.Nonce != old.Nonce {
		err = ErrNonceMismatch
	}

	if err != nil {
		if serr := c.store.save(old); serr != nil {
			return "", serr
		}

		return "", err
	}

	old.IDToken, old.Expiry = tr.IDToken, cl.Expiry
	if err := c.store.save(old); err != nil {
		// The token is good for this call even if the disk is not; say so,
		// because the next process will find the old (spent) sign-in.
		fmt.Fprintf(c.prompt, "oidcauth: warning: the refreshed sign-in could not be saved (%v); the next refresh may ask you to sign in again\n", err)
	}

	return tr.IDToken, nil
}

// Logout forgets the sign-in. When the stored sign-in belongs to this
// context's issuer and client, and the provider has a revocation endpoint
// (RFC 7009), the refresh token is revoked there first, best effort. A
// sign-in made for another issuer or client is only cleared locally: its
// token is never sent to this issuer. The local store is cleared whatever
// the provider says; a revocation failure is returned separately, only
// for the caller to mention.
func (c *Client) Logout(ctx context.Context) (revokeErr error, err error) {
	lock, err := c.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer lock.Close()

	t, lerr := c.loadMine()
	if lerr == nil && t.RefreshToken != "" {
		revokeErr = c.revoke(ctx, t.RefreshToken)
	}

	return revokeErr, c.store.clear()
}

// lock takes the refresh lock, creating the tokens directory if needed.
func (c *Client) lock(ctx context.Context) (io.Closer, error) {
	if err := os.MkdirAll(c.store.dir, 0o700); err != nil {
		return nil, fmt.Errorf("oidcauth: token store: %v", err)
	}

	return lockExclusive(ctx, c.store.lockPath())
}

// revoke posts the refresh token to the provider's revocation endpoint.
// RFC 7009 §2.2: success is a 200 with any body, often an empty one.
func (c *Client) revoke(ctx context.Context, refreshToken string) error {
	p, err := c.discover(ctx)
	if err != nil {
		return err
	}

	if p.RevocationEndpoint == "" {
		return nil
	}

	return c.postForm(ctx, p.RevocationEndpoint, url.Values{
		"token":           {refreshToken},
		"token_type_hint": {"refresh_token"},
		"client_id":       {c.cfg.ClientID},
	}, nil)
}
