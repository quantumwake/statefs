// audit.go — who made a change, for the directory's change log lines.
//
// Each line that records a change (a grant set or removed, a member added,
// a password set, a namespace created) names:
//
//	by               the caller (callerName: the seat, "operator", or the
//	                 seat and the application acting for it)
//	by_seat          the caller's membership id ("" for the operator)
//	credential_kind  password | api_key | public_key | jwt_claims, or
//	                 cluster_token for the operator
//	credential_id    the authenticator behind the acting token
//	jti              the acting token (statefs_token_issue, RFC-0019 §8)
//	tenant           the tenant the change is in
//
// and its own target fields. A line never holds a secret: no password, no
// token, no key, no hash. The credential is read from the token's issue
// row; a failed read leaves the two credential fields "unknown" and never
// fails the change, which has already happened.
package api

import (
	"net/http"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// changedBy answers the log fields that name who made a change.
func (s *Server) changedBy(r *http.Request, id auth.Identity, tenant string) []any {
	fields := []any{"by", callerName(id), "by_seat", id.MembershipID, "tenant", tenant}
	if id.Username == "" {
		return append(fields, "credential_kind", "cluster_token", "credential_id", "", "jti", "")
	}

	jti := s.bearerJTI(r)
	kind, credID, found, err := s.identity.TokenCredential(r.Context(), jti)
	if err != nil || !found {
		kind, credID = "unknown", "unknown"
	}

	return append(fields, "credential_kind", kind, "credential_id", credID, "jti", jti)
}

// logChange writes one change line: what changed, its target fields, then
// who changed it.
func (s *Server) logChange(r *http.Request, what string, id auth.Identity, tenant string, target ...any) {
	s.log.Info(what, append(target, s.changedBy(r, id, tenant)...)...)
}
