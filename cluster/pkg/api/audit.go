// audit.go — who made a change, for the directory's change log lines.
//
// Each line that records a change (a grant set or removed, a member added,
// a password set, a namespace created) names:
//
//	caller_kind      operator (the cluster credential, verified), seat (an
//	                 acting token with a seat), bearer (a signed token that
//	                 names no seat: by is its sub), or unknown (no
//	                 credential that names anybody: dev mode, no bearer)
//	by               the caller (callerName: the seat, or the seat and the
//	                 application acting for it; "operator"; "unknown")
//	by_seat          the caller's membership id ("" for the operator)
//	credential_kind  password | api_key | public_key | jwt_claims for a
//	                 seat; cluster_token for the operator; none for unknown
//	credential_id    the authenticator behind the acting token
//	jti              the acting token (statefs_token_issue, RFC-0019 §8)
//	tenant           the tenant the change is in
//	authorized_by    cluster_token, only when the cluster credential came
//	                 with a seat's bearer and authorised the write
//
// and its own target fields. A seat named "operator" is still
// caller_kind=seat. A line never holds a secret: no password, no token,
// no key, no hash. The credential is read from the token's issue row; a
// failed or missing read writes "unknown", is logged as a warning, and
// never fails the change, which has already happened.
package api

import (
	"context"
	"net/http"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// changer is who made a change: the seat of the acting token (zero for
// none), the sub of a signed bearer that names no seat, whether the
// cluster credential was verified, and the tenant.
type changer struct {
	id       auth.Identity
	sub      string
	operator bool
	tenant   string
}

// credentialReadLimit bounds the one read behind a change line: a slow
// database must not hold an answer whose change has already happened.
const credentialReadLimit = 2 * time.Second

// seatChanger is the caller of a tenant-plane route (actor).
func seatChanger(a actor) changer {
	return changer{id: a.Identity, operator: a.operator, tenant: a.tenant.Slug}
}

// clusterChanger names the operator, or a cluster seat, on a cluster
// route that changes a tenant. tenant is the tenant the change is in.
func clusterChanger(id auth.Identity, operator bool, tenant string) changer {
	return changer{id: id, operator: operator, tenant: tenant}
}

// changedBy answers the log fields that name who made a change. A seat is
// a membership, never a name: a seat named "operator" is a seat.
func (s *Server) changedBy(r *http.Request, c changer) []any {
	if c.id.MembershipID != "" {
		return s.seatFields(r, c)
	}

	if c.sub != "" {
		return authorized([]any{"caller_kind", "bearer", "by", c.sub, "by_seat", "", "tenant", c.tenant,
			"credential_kind", "unknown", "credential_id", "", "jti", s.bearerJTI(r)}, c)
	}

	if c.operator {
		return []any{"caller_kind", "operator", "by", "operator", "by_seat", "", "tenant", c.tenant,
			"credential_kind", "cluster_token", "credential_id", "", "jti", ""}
	}

	return []any{"caller_kind", "unknown", "by", "unknown", "by_seat", "", "tenant", c.tenant,
		"credential_kind", "none", "credential_id", "", "jti", ""}
}

// authorized adds authorized_by when the verified cluster credential came
// with a bearer and authorised the write; the bearer is still who it was
// done for.
func authorized(fields []any, c changer) []any {
	if !c.operator {
		return fields
	}

	return append(fields, "authorized_by", "cluster_token")
}

// seatFields names a seat and the credential behind its acting token.
func (s *Server) seatFields(r *http.Request, c changer) []any {
	jti := s.bearerJTI(r)
	// The change has happened: a client that hangs up now must not cost
	// the line its credential, and a slow read must not hold the answer.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), credentialReadLimit)
	defer cancel()
	kind, credID, found, err := s.identity.TokenCredential(ctx, jti)
	if err != nil || !found {
		s.log.Warn("change log: no credential for the token", "jti", jti, "error", err)
		kind, credID = "unknown", "unknown"
	}

	return authorized([]any{"caller_kind", "seat", "by", callerName(c.id), "by_seat", c.id.MembershipID, "tenant", c.tenant,
		"credential_kind", kind, "credential_id", credID, "jti", jti}, c)
}

// logChange writes one change line: what changed, its target fields, then
// who changed it.
func (s *Server) logChange(r *http.Request, what string, c changer, target ...any) {
	s.log.Info(what, append(target, s.changedBy(r, c)...)...)
}
