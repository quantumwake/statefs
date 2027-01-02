// The ACTING identity (RFC-0011 v2): every credential that acts — an
// acting token, a grant ticket — is exactly ONE (identity, tenant). The
// exchange (/auth/token) resolves an authenticator to an identity, picks
// the membership, and projects THIS into claims. Scoping claims live
// under claims["scope"] (the tenant wall — what listings intersect);
// identity bookkeeping rides at the top level for handlers, tickets,
// and audit — never as a search constraint.
package auth

// Capabilities a credential may exercise (RFC-0011 v2, per-key
// narrowing): they bound what the acting token can do BELOW the seat's
// rights — a key never exceeds its membership + grants.
const (
	CapRead   = "read"   // list, scan, query, find by name
	CapWrite  = "write"  // create namespaces, append
	CapOwn    = "own"    // what is MINE: lifecycle + grants on namespaces I own, my own credentials
	CapManage = "manage" // the tenant plane: members, others' credentials, any namespace — admin seats only
)

// AllCaps is a password login's (the person's) full power.
var AllCaps = []string{CapRead, CapWrite, CapOwn, CapManage}

// DefaultCaps is what a credential gets when nobody narrows it: enough
// to create, use, manage, and share one's own namespaces; never the
// tenant plane (docs/cluster/PERMISSIONS.md §5).
var DefaultCaps = []string{CapRead, CapWrite, CapOwn}

// ValidCap answers whether a capability name is known.
func ValidCap(c string) bool {
	return c == CapRead || c == CapWrite || c == CapOwn || c == CapManage
}

// ClusterTenantSlug is the reserved tenant every cluster seat lives in
// (RFC-0015 §3, RFC-0019 §6.2). It lives in auth, the lowest layer that
// must reason about it, because Can's scope rule is seat-aware; the
// store re-exports it as postgres.ClusterTenantSlug for the rules that
// hide and protect the row itself.
const ClusterTenantSlug = "_cluster"

// Cluster-seat scopes (RFC-0019 §6.2): capability names valid only on a
// membership in the reserved _cluster tenant — an application's ceiling,
// a vocabulary distinct from (and narrower than) an operator's
// read/write/manage. manage on a cluster seat implies all four (Can).
const (
	ScopeTenantCreate = "tenant.create" // create a tenant + its first admin
	ScopeTenantRead   = "tenant.read"   // list tenants this seat created (or all, with manage)
	ScopeMemberCreate = "member.create" // seat a member in a tenant this seat created
	ScopeEnrollMint   = "enroll.mint"   // mint enrollment tokens and invitations there
)

// ClusterScopes lists the four scope names in one place (normalizeCaps'
// seat-aware validation, a console's capability picker).
var ClusterScopes = []string{ScopeTenantCreate, ScopeTenantRead, ScopeMemberCreate, ScopeEnrollMint}

// ValidScope answers whether a capability name is one of the cluster-seat
// scopes (RFC-0019 §6.2) — a vocabulary distinct from ValidCap's ordinary
// tenant-plane four.
func ValidScope(c string) bool {
	for _, s := range ClusterScopes {
		if c == s {
			return true
		}
	}

	return false
}

// Identity is a resolved acting principal: who, in which tenant, with
// which capabilities.
type Identity struct {
	IdentityID   string   `json:"identity_id"`
	Username     string   `json:"username"`
	Kind         string   `json:"kind"` // person | service | agent
	TenantID     string   `json:"tenant_id"`
	TenantSlug   string   `json:"tenant"`
	MembershipID string   `json:"membership_id"`
	IsAdmin      bool     `json:"is_admin"`
	Caps         []string `json:"caps"`

	// Actor and ActorMembership name the application that minted an act_as
	// token, and its _cluster membership. They are empty on every other
	// token. Claims omits the two keys when Actor is empty, so an ordinary
	// token's claim set stays what it was. A request that carries
	// ActorMembership reads that application's seat and its act_as right.
	// The subject's own grants still open a namespace.
	Actor           string `json:"-"`
	ActorMembership string `json:"-"`

	// JTI is the id of this acting token. A cluster seat's request, and an
	// act_as token, read the key that minted the token when JTI is set.
	// Empty when the token carries no jti claim.
	JTI string `json:"-"`

	// Via says how the acting token was obtained when that limits what it
	// may do: ViaIDToken for a token minted from an external id_token,
	// which may never mint a durable credential for anybody (api/idtoken.go);
	// ViaSponsored for one minted from a sponsored credential (RFC-0034),
	// which mints no credential at all. "" on every other token; Claims
	// omits the "via" key then, so their claim sets are unchanged.
	Via string `json:"-"`

	// SponsorSeat (RFC-0034) is the membership id of the seat that minted
	// the sponsored credential this token came from: the ticket route
	// re-checks that seat's sign-ins for such a token. "" (and no claim)
	// otherwise.
	SponsorSeat string `json:"-"`

	// SponsoredCredential (RFC-0034) is the id of that sponsored
	// credential: the ticket route refuses such a token once the
	// credential is revoked or past its hard expiry. "" (and no claim)
	// otherwise.
	SponsoredCredential string `json:"-"`

	// Account marks an acting token minted through the exchange's ACCOUNT
	// path (RFC-0031: an account's own seat, not a provider mapping). The
	// tenant plane narrows what such a session may do when seating
	// members (api seatingRestricted). false, and no claim, otherwise.
	Account bool `json:"-"`

	// SponsorSignIn marks an acting token whose seat works only while its
	// sponsor keeps signing in (RFC-0031 phase 2, api/sponsors.go): the
	// ticket route re-checks the sponsor for such a token, and only for
	// one. false, and no claim, otherwise.
	SponsorSignIn bool `json:"-"`
}

// ViaIDToken marks an acting token minted from an id_token (Identity.Via).
const ViaIDToken = "id_token"

// ViaSponsored marks an acting token minted from a sponsored credential
// (Identity.Via, RFC-0034).
const ViaSponsored = "sponsored"

// Can answers whether the credential carries a capability. manage
// implies own: the tenant plane is strictly more than "what is mine",
// so a key minted with manage before own existed keeps its lifecycle
// rights (PERMISSIONS.md §5). On a cluster seat — and ONLY there —
// manage additionally implies every RFC-0019 scope (§6.2): the scope
// vocabulary means nothing on a tenant seat, so a tenant admin's manage
// key must never satisfy a scope check even if one is ever asked of it.
func (id Identity) Can(cap string) bool {
	onClusterSeat := id.TenantSlug == ClusterTenantSlug
	for _, c := range id.Caps {
		if c == cap {
			return true
		}

		if c != CapManage {
			continue
		}

		if cap == CapOwn || (onClusterSeat && ValidScope(cap)) {
			return true
		}
	}

	return false
}

// Claims projects the acting identity into the claim currency. act and
// act_membership (RFC-0019 amendment §17) are emitted only when Actor is
// set — an ordinary exchange's claim set is untouched by this amendment.
func (id Identity) Claims() Claims {
	c := Claims{
		"sub":        id.Username,
		"identity":   id.IdentityID,
		"kind":       id.Kind,
		"tenant":     id.TenantSlug,
		"tenant_id":  id.TenantID,
		"membership": id.MembershipID,
		"is_admin":   id.IsAdmin,
		"caps":       id.Caps,
		"scope":      map[string]any{"tenant": id.TenantSlug},
	}

	if id.Actor != "" {
		c["act"] = id.Actor
		c["act_membership"] = id.ActorMembership
	}

	if id.Via != "" {
		c["via"] = id.Via
	}

	if id.Account {
		c["account"] = true
	}

	if id.SponsorSignIn {
		c["sponsor_signin"] = true
	}

	if id.SponsorSeat != "" {
		c["sponsor_seat"] = id.SponsorSeat
	}

	if id.SponsoredCredential != "" {
		c["sponsored_credential"] = id.SponsoredCredential
	}

	if id.JTI != "" {
		c["jti"] = id.JTI
	}

	return c
}

// IdentityFromClaims is the inverse projection (handlers read the
// acting identity back out of a validated bearer). ok=false for legacy /
// break-glass claims that carry no tenant identity.
func IdentityFromClaims(c Claims) (Identity, bool) {
	id := Identity{
		Username:     str(c["sub"]),
		IdentityID:   str(c["identity"]),
		Kind:         str(c["kind"]),
		TenantSlug:   str(c["tenant"]),
		TenantID:     str(c["tenant_id"]),
		MembershipID: str(c["membership"]),
	}
	id.IsAdmin, _ = c["is_admin"].(bool)
	id.Caps = capsOf(c["caps"])
	// act/act_membership (RFC-0019 amendment §17): absent on every
	// ordinary token, in which case str answers "" — the same zero value
	// Actor/ActorMembership start from, so this is a no-op there.
	id.Actor = str(c["act"])
	id.ActorMembership = str(c["act_membership"])
	id.JTI = str(c["jti"])
	id.Via = str(c["via"])
	id.Account, _ = c["account"].(bool)
	id.SponsorSignIn, _ = c["sponsor_signin"].(bool)
	id.SponsorSeat = str(c["sponsor_seat"])
	id.SponsoredCredential = str(c["sponsored_credential"])
	return id, id.IdentityID != "" && id.TenantID != "" && id.MembershipID != ""
}

// capsOf reads the caps claim (a JSON array after a round trip, or the
// []string the exchange just built).
func capsOf(v any) []string {
	switch vv := v.(type) {
	case []string:
		return vv
	case []any:
		out := make([]string, 0, len(vv))
		for _, x := range vv {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}

		return out
	}

	return nil
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// bookkeeping claims are facts about the caller, never scope constraints.
var bookkeeping = map[string]bool{
	"sub": true, "role": true, "identity": true, "kind": true, "tenant_id": true,
	"membership": true, "is_admin": true, "caps": true, "scope": true,
	// act/act_membership (RFC-0019 amendment §17): facts about who acted,
	// never a scope constraint a search could narrow on.
	"act": true, "act_membership": true, "jti": true,
	// v1 keys, tolerated on old tokens until they age out:
	"user": true, "key_hash": true,
}

// ScopeOf answers a claim set's SCOPING claims: the nested "scope"
// object when the credential came from the exchange, else (env
// break-glass / legacy JWTs) every non-bookkeeping top-level claim.
func ScopeOf(claims Claims) map[string]any {
	if s, ok := claims["scope"].(map[string]any); ok {
		out := make(map[string]any, len(s))
		for k, v := range s {
			out[k] = v
		}

		return out
	}

	out := map[string]any{}
	for k, v := range claims {
		if bookkeeping[k] {
			continue
		}

		out[k] = v
	}

	return out
}
