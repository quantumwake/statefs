// Data-plane grant tickets (RFC-0011, O-B+): when the deployment mints
// them, every append/scan to a member carries a short-TTL signed ticket
// plus a request MAC — fetched from the directory once per namespace per
// TTL, cached, and attached transparently. Deployments without minting
// (dev rigs) behave exactly as before: the first probe answers 404 with the
// text "ticket minting not enabled", and signing stays off for the client's
// lifetime. Any other 404 of the directory is about one namespace, and only
// that one fails.
package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
)

// ticketCache holds fetched tickets per namespace (guarded; the Client
// is used concurrently).
type ticketCache struct {
	mu       sync.Mutex
	byNS     map[string]cachedTicket
	disabled bool // directory answered "minting not enabled"
}

// cachedTicket is one namespace's live grant.
type cachedTicket struct {
	raw string
	exp time.Time
	// kinds is the list of row kinds in the answer (RFC-0035): nil = no
	// rules, empty = no kind is allowed. kindsKnown is false for a ticket
	// that an earlier version of this client left on disk without them.
	kinds      []string
	kindsKnown bool
}

// signDataPlane attaches the ticket header set to a member request.
// No bearer configured, or a directory without minting = no-op.
func (c *Client) signDataPlane(ctx context.Context, req *http.Request, namespace, verb string, body []byte) error {
	if !c.hasCustomerCredential() || c.Directory == "" {
		return nil
	}

	raw, err := c.grantTicket(ctx, namespace, verb)
	if err != nil {
		return err
	}

	if raw == "" {
		return nil // minting disabled on this deployment
	}

	return ticket.SignRequest(req, raw, body, time.Now())
}

// mintingOffText is the directory's answer when it signs no tickets. The text
// is part of the contract: a 404 for one namespace has another one.
const mintingOffText = "ticket minting not enabled"

// noRouteText is what Go's HTTP server answers for a path that it does not
// have.
const noRouteText = "404 page not found"

// mintingOff reports that a 404 of the ticket route is about the deployment,
// not about the namespace that was asked for.
func mintingOff(body []byte) bool {
	var answer struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &answer) == nil {
		return answer.Error == mintingOffText
	}

	return strings.TrimSpace(string(body)) == mintingOffText
}

// grantTicket answers a live ticket for a namespace covering ONE verb
// (asking for exactly what the operation needs is what lets a read-only
// grant scan), fetching or refreshing (30s before expiry) through the
// directory as needed. "" with a nil error = the deployment mints none.
func (c *Client) grantTicket(ctx context.Context, namespace, verb string) (string, error) {
	t, err := c.liveTicket(ctx, namespace, verb, false)
	return t.raw, err
}

// liveTicket is grantTicket with the whole cached entry. With needKinds, a
// held ticket whose kinds are not known is not used, and a new one is
// fetched.
func (c *Client) liveTicket(ctx context.Context, namespace, verb string, needKinds bool) (cachedTicket, error) {
	var none cachedTicket
	key := namespace + "|" + verb
	c.tickets.mu.Lock()
	if c.tickets.disabled {
		c.tickets.mu.Unlock()
		return none, nil
	}

	if t, ok := c.tickets.byNS[key]; ok && time.Now().Before(t.exp.Add(-30*time.Second)) && (t.kindsKnown || !needKinds) {
		c.tickets.mu.Unlock()
		return t, nil
	}
	c.tickets.mu.Unlock()

	// A ticket this process has not seen may still be live from the last
	// one: every CLI run is a new process, and minting is a round trip to
	// the directory. The key carries the verb, so a read ticket is never
	// presented for a write (cache.go).
	if t, ok := c.cachedTicket(namespace, verb); ok && (t.kindsKnown || !needKinds) {
		c.rememberTicket(key, t)
		return t, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.Directory+"/auth/ticket?ns="+url.QueryEscape(namespace)+"&verbs="+verb, nil)
	if err != nil {
		return none, err
	}

	if err := c.authorize(ctx, req); err != nil {
		return none, err
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return none, err
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		// This deployment mints no tickets: remember, and stop asking.
		if resp.StatusCode == http.StatusNotFound && mintingOff(msg) {
			c.tickets.mu.Lock()
			c.tickets.disabled = true
			c.tickets.mu.Unlock()
			return none, nil
		}

		// A directory that is older than tickets has no such route. This
		// request goes out unsigned, as it must there. It is not remembered: a
		// wrong turn in front of a directory can give the same answer.
		if resp.StatusCode == http.StatusNotFound && strings.TrimSpace(string(msg)) == noRouteText {
			return none, nil
		}

		return none, fmt.Errorf("ticket %s: HTTP %d: %s", namespace, resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	var out struct {
		Ticket string   `json:"ticket"`
		Exp    int64    `json:"exp"`
		Kinds  []string `json:"kinds"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return none, err
	}

	t := cachedTicket{raw: out.Ticket, exp: time.Unix(out.Exp, 0), kinds: out.Kinds, kindsKnown: true}
	c.rememberTicket(key, t)

	// Kept for the NEXT process too, until 30s before it expires — the
	// same margin the in-memory copy uses, so both agree on when a ticket
	// is too old to present.
	if held, err := json.Marshal(heldTicket{Ticket: out.Ticket, Exp: out.Exp, Kinds: out.Kinds, KindsKnown: true}); err == nil {
		c.cachePut(c.ticketKey(namespace, verb), held, time.Unix(out.Exp, 0))
	}
	return t, nil
}

// heldTicket is what the cache holds: the ticket and when it dies. The
// expiry is stored beside it rather than read back out of the ticket,
// because reading a ticket without verifying it is a habit worth not
// having — and the client has no public key to verify with.
type heldTicket struct {
	Ticket string `json:"ticket"`
	Exp    int64  `json:"exp"`
	// Kinds keeps "no rules" (null) apart from "no kind" ([]).
	Kinds      []string `json:"kinds"`
	KindsKnown bool     `json:"kinds_known,omitempty"`
}

// cachedTicket answers a ticket kept by an earlier process, if one is
// still live with the same 30s margin the in-memory copy uses.
func (c *Client) cachedTicket(namespace, verb string) (t cachedTicket, ok bool) {
	b, ok := c.cacheGet(c.ticketKey(namespace, verb))
	if !ok {
		return cachedTicket{}, false
	}

	var held heldTicket
	if err := json.Unmarshal(b, &held); err != nil || held.Ticket == "" || held.Exp == 0 {
		c.cacheDrop(c.ticketKey(namespace, verb))
		return cachedTicket{}, false
	}

	exp := time.Unix(held.Exp, 0)
	if !time.Now().Before(exp.Add(-30 * time.Second)) {
		c.cacheDrop(c.ticketKey(namespace, verb))
		return cachedTicket{}, false
	}

	return cachedTicket{raw: held.Ticket, exp: exp, kinds: held.Kinds, kindsKnown: held.KindsKnown}, true
}

// rememberTicket puts a ticket in this process's own map.
func (c *Client) rememberTicket(key string, t cachedTicket) {
	c.tickets.mu.Lock()
	defer c.tickets.mu.Unlock()
	if c.tickets.byNS == nil {
		c.tickets.byNS = map[string]cachedTicket{}
	}

	c.tickets.byNS[key] = t
}

// getJSONData is the member data-plane GET: ticket-signed when the
// deployment mints, with ONE refresh-and-retry on 401 (a grant can be
// revoked mid-TTL) — a second 401 surfaces honestly. A namespace that moved
// to another node group is asked for there, once.
func (c *Client) getJSONData(ctx context.Context, url, namespace string, out any) error {
	_, err := c.getJSONDataAt(ctx, url, namespace, out)
	return err
}

// getJSONDataAt is getJSONData that also answers the address that served the
// request: another one than url when the namespace moved to another group.
func (c *Client) getJSONDataAt(ctx context.Context, url, namespace string, out any) (served string, err error) {
	moved := false
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return "", err
		}

		req.Header.Set("Accept", "application/json")
		if err := c.signDataPlane(ctx, req, namespace, ticket.VerbRead, nil); err != nil {
			return "", err
		}

		resp, err := c.HTTP.Do(req)
		if err != nil {
			return "", err
		}

		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && c.hasCustomerCredential() {
			resp.Body.Close()
			c.dropTicket(namespace)
			c.dropBearer()
			continue
		}

		if next, ok := c.movedURL(ctx, resp, url, namespace); ok && !moved {
			url, moved = next, true
			continue
		}

		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			msg, text := readRefusalBody(resp.Body)
			err := fmt.Errorf("%s answered HTTP %d: %s", url, resp.StatusCode, text)
			return "", wrapIfOverBudget(err, resp.StatusCode, resp.Header, msg)
		}

		dec := json.NewDecoder(resp.Body)
		dec.UseNumber() // exact int64s — float64 corrupts values past 2^53
		return url, dec.Decode(out)
	}
}

// hasCustomerCredential answers whether this client acts as a customer
// identity at all (pre-issued bearer or exchangeable credentials).
func (c *Client) hasCustomerCredential() bool {
	return c.Bearer != "" || c.Credentials.Configured()
}

// dropTicket forgets a namespace's cached tickets (after a member 401 —
// e.g. a grant revoked mid-TTL) so the next attempt re-fetches.
// dropTicket forgets a namespace's grants after the member refused them.
//
// It has to reach the disk as well as the map. A ticket kept between
// processes outlives the process that was told it was no good: clearing
// only the map leaves the revoked ticket on disk, where the retry's own
// mint reads it back and presents it again. The command then fails on a
// second 401 rather than re-minting, every command from every process
// does the same until the entry expires, and revocation is never honoured
// across processes at all.
func (c *Client) dropTicket(namespace string) {
	// The disk entry goes first: a reader that finds no ticket in memory
	// reads the disk, and must not put the dropped ticket back.
	for _, verb := range ticketVerbs {
		c.cacheDrop(c.ticketKey(namespace, verb))
	}

	c.tickets.mu.Lock()
	for k := range c.tickets.byNS {
		if strings.HasPrefix(k, namespace+"|") {
			delete(c.tickets.byNS, k)
		}
	}
	c.tickets.mu.Unlock()
}

// dropTicketVerb forgets one verb's ticket for namespace, in this process
// and on disk: a member refused a row kind that the ticket did not allow
// (RFC-0035), and a new ticket carries the kinds as they are now.
func (c *Client) dropTicketVerb(namespace, verb string) {
	// The disk entry goes first, as in dropTicket.
	c.cacheDrop(c.ticketKey(namespace, verb))

	c.tickets.mu.Lock()
	delete(c.tickets.byNS, namespace+"|"+verb)
	c.tickets.mu.Unlock()
}

// ticketVerbs is every verb a ticket is minted for. A revocation drops
// all of them: the member refused this namespace's authority, and which
// verb happened to be asked for says nothing about which others were
// minted earlier and are still on disk.
var ticketVerbs = []string{ticket.VerbRead, ticket.VerbWrite}
