// ticketgate.go — the one door every ticket-gated route on this member
// passes through (RFC-0019 §15.5, D-A9 amended 2026-09-13).
//
// There are two questions to answer on such a request and they used to
// be answered in two places: does the ticket verify (pkg/ticket), and —
// once it does — is the browser origin that presented it one the
// application owning the ticket's tenant actually registered
// (node.Node.CORSOriginAllowedForTenant). The second question is only
// askable AFTER the first, because the tenant claim it reads is
// trustworthy only once the signature has been checked, and it is easy
// to add a ticket-gated route and forget it: that is exactly how the
// index-read routes (index_routes.go) were first built with the
// union-only check while the two state routes had the narrower one.
// ticketGate makes the pair inseparable — a route holds a gate, not a
// verifier, so there is nothing left to forget.

package main

import (
	"net/http"
	"time"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/admit"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// ticketGate is the verifier plus D-A9's per-tenant origin narrowing.
// A nil verifier is an open data plane (a dev rig without a directory):
// the gate admits everything, exactly as the bare verifier check did.
type ticketGate struct {
	adm      admission // read/write fair-share ceilings, exempt set, shed counter
	verifier *ticket.Verifier
	member   *node.Node
}

// newTicketGate pairs this member's verifier with the member itself, so
// the origin narrowing reads the very allowlist the settings pull last
// applied. member may be nil only in tests that exercise the verifier
// alone; the narrowing is then skipped and the union-only middleware is
// the whole of CORS.
func newTicketGate(verifier *ticket.Verifier, member *node.Node, adm admission) ticketGate {
	return ticketGate{verifier: verifier, member: member, adm: adm}
}

// allow gates one request against the ticket AND the origin, writing its
// own refusal: 401 when the ticket does not verify for this namespace and
// verb, 421 when it names another node group (RFC-0036), 403 when it does but the browser origin presenting it is not one
// the ticket's own tenant admits. body must be the exact bytes the caller
// sent — the ticket's MAC is computed over their SHA-256, so handing nil
// to a request that has a body refuses every correctly signed caller. A
// handler that gets false back is done.
func (g ticketGate) allow(w http.ResponseWriter, r *http.Request, namespace, verb string, body []byte) bool {
	_, ok := g.allowWithTicket(w, r, namespace, verb, body)
	return ok
}

// allowWithTicket is allow, handing back the verified ticket as well: a
// stream (RFC-0025) must end at the ticket's Exp, so the route needs the
// payload the gate verified, not a second parse. With no verifier (an open
// rig) the ticket is the zero value and Exp is 0 — callers treat 0 as "no
// bound".
func (g ticketGate) allowWithTicket(w http.ResponseWriter, r *http.Request, namespace, verb string, body []byte) (ticket.Payload, bool) {
	if g.verifier == nil {
		return ticket.Payload{}, true
	}

	payload, err := g.verifier.VerifyRequest(r, namespace, verb, body, time.Now())
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "valid grant ticket required"})
		return ticket.Payload{}, false
	}

	// The namespace belongs to another group: this member can hold an old
	// copy of it, from before a move. Serving it would give old rows, and an
	// append would be lost (RFC-0036 §4).
	if g.member != nil && !payload.ForGroup(g.member.GroupID()) {
		writeCapError(w, http.StatusMisdirectedRequest, "this namespace belongs to another node group; ask the directory for its address", ticket.CodeWrongGroup)
		return ticket.Payload{}, false
	}

	// Fair-share admission: the read and the write
	// ceiling are each split across the identities active now, keyed by the
	// VERIFIED subject (a forged ticket does not verify). A write route
	// charges the write ceiling, everything else the read ceiling, so a read
	// storm cannot steal write budget. Platform identities are exempt but
	// still pass the coarse per-IP guard and the request caps.
	if !g.adm.exempt[payload.User] {
		limiter := g.adm.read
		if verb == ticket.VerbWrite {
			limiter = g.adm.write
		}

		if ok, retryAfter := limiter.Allow(payload.User); !ok {
			g.adm.counter.inc()
			admit.WriteTooManyRequests(w, retryAfter)
			return ticket.Payload{}, false
		}
	}

	// The tighter check (RFC-0019 §15.5, amended): a ticket naming a
	// tenant an application created may only be presented from THAT
	// application's own origin (or the operator's), never another
	// application's, even though both sit on the cluster-wide union the
	// CORS middleware admits. A request with no Origin header is not a
	// browser call and is unaffected.
	if g.member == nil {
		return payload, true
	}

	if g.member.CORSOriginAllowedForTenant(payload.Tenant, r.Header.Get("Origin")) {
		return payload, true
	}

	writeJSON(w, http.StatusForbidden, map[string]string{"error": "origin not permitted for this tenant"})
	return ticket.Payload{}, false
}
