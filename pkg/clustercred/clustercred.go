// Package clustercred is the CLUSTER-PLANE credential port (RFC-0011
// §12.5): how statefs services — primaries, replicas, the directory,
// query members — prove themselves to EACH OTHER. It is deliberately
// separate from the producer/consumer identity model: cluster keys are
// operator-managed infrastructure secrets, not identities.
//
// Attach stamps an outgoing request; Verify checks an incoming one. The
// v1 implementation is one static shared token. A rotating or epoch
// mechanism (overlapping key pairs, key ids in the header) is a later
// implementation of the same port — call sites never change.
package clustercred

import (
	"crypto/subtle"
	"net/http"
)

// Header carries the cluster credential on the wire.
const Header = "X-Cluster-Token"

// Credential is the port.
type Credential interface {
	// Attach stamps req with this side's credential (no-op when open).
	Attach(req *http.Request)
	// Verify answers whether r carries a valid credential. An OPEN
	// credential (dev rigs, nothing configured) verifies everything —
	// the deployment, not the call site, decides whether the plane is
	// gated.
	Verify(r *http.Request) bool
	// Enabled reports whether the plane is gated at all.
	Enabled() bool
}

// Static is the v1 credential: one shared token, compared in constant
// time. Empty = open plane.
type Static struct {
	token string
}

// NewStatic wraps a configured token ("" = open).
func NewStatic(token string) Static {
	return Static{token: token}
}

// Attach implements Credential.
func (s Static) Attach(req *http.Request) {
	if s.token == "" {
		return
	}

	req.Header.Set(Header, s.token)
}

// Verify implements Credential.
func (s Static) Verify(r *http.Request) bool {
	if s.token == "" {
		return true
	}

	return subtle.ConstantTimeCompare([]byte(r.Header.Get(Header)), []byte(s.token)) == 1
}

// Enabled implements Credential.
func (s Static) Enabled() bool {
	return s.token != ""
}

// Presented reports whether r carries ANY cluster credential — used by
// handlers that must decide between the operator plane and a bearer
// plane before verifying either.
func Presented(r *http.Request) bool {
	return r.Header.Get(Header) != ""
}
