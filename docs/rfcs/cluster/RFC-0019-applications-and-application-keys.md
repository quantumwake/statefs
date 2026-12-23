# RFC-0019 — Applications and application keys: a keypair-proven caller at the cluster plane

- **Decision:** Adopted 2026-09-13: Option B (an identity with a cluster seat); for Q1, the names application and application key; for Q2 to Q7, the proposed defaults. Proposal earlier the same day.
- **Build:** ✅ built 2026-09-13: §10 steps 1 to 5; see the status-as-built note below the header
- **Series:** cluster
- **Parent:** [RFC-0011](RFC-0011-identity-model.md) (the identity model), [RFC-0015](RFC-0015-operator-identity.md) §3 (cluster seats, D-T3)
- **Depends on:** RFC-0011 §12.1 to §12.5 as built; RFC-0015 §3 (decided, not built); [PERMISSIONS.md](../../cluster/PERMISSIONS.md); [ENROLLMENT.md](../../cluster/ENROLLMENT.md)
- **Delivered by:** not scheduled; §10 is the order
- **Decisions:** D-A1 to D-A7; D-A8 to D-A10 (§15, decided and built 2026-09-13, released in v0.5.22); D-A11 to D-A13 (§16, §17 and §18: application-created namespaces and act_as released in v0.5.25, the signature-verify route released in v0.5.27)
- **Related:** an application's request of 2026-09-13; an earlier identity decision (the closed identity thread, see §1)
- **Verified against:** commit `9764aa98`, 2026-09-13.

> ## Status as built (2026-09-13, the change)
>
> **Built**, verified by `cluster/pkg/api/applications_test.go` (18 oracles), `cluster/pkg/postgres/applications_test.go` (4), the matrix rows in `permissions_matrix_test.go`, the applications chapter of the identity smoke (9 oracles, 24 in all, passing on the kind rig rebuilt from this branch; the script is not in this repository), and the console's applications tab verified by screenshot on that rig:
>
> - The kind `application` (`cluster/pkg/api/identity.go`, `kindApplication`), keys-only, never `is_admin` (refused at seating and on `PATCH`), seated only in `_cluster`; the `_cluster` row seeded by migration, never listed, routed, or deleted (`cluster/pkg/postgres/identity.go`, `applications.go`).
> - Scopes as capabilities (`cluster/pkg/auth/identity.go`, `ScopeTenantCreate` and siblings; `Can` implies them from `manage` on a cluster seat only). **An application's key carries scopes only**: both mint sites (`handleEnrollTokens`, `handleAuthenticators`) refuse the tenant-plane words for kind `application`, an empty list means every scope, and an api key is refused (`applicationKeyCaps`). Without that rule an application enrolled with no caps would have held `write` and passed the node plane; found in the third pass.
> - The exchange at `/auth/token` with `tenant: _cluster`; nonce memory in `verifyAssertion` for every subject, an empty nonce refused in `auth.VerifyAssertion` (D-A4); `statefs_assertion_nonce` swept beside identity retirement. Every `/auth/token` call must carry a freshly signed assertion — a re-sent one, including one re-sent after the exchange answers "choose a tenant" (ENROLLMENT.md §2), is a replay of the same (sub, nonce) pair and answers 401, never a second acceptance (2026-09-13 release review, F9).
> - The cluster plane: `authorizeCluster` accepts a cluster-seat bearer holding `write` or `manage` (RFC-0015 §3's door); `authorizeClusterScope` gates the two tenant routes. `operatorActor` verifies the machine credential itself, never `authorizeCluster`: a review pass found that a cluster seat holding `manage` plus any junk `X-Cluster-Token` had become the unbounded operator (`TestClusterTokenHeaderNeverPromotesABearer`).
> - The tenant plane: `clusterSeatActor` with a **closed route table** (`clusterSeatRoutes`: members GET and POST, invitations GET and POST, enroll-tokens POST); every other tenant route is 403 for an application (`TestApplicationRouteCeilingIsClosed`); `confinedTenant` applies D-A3, lifted by `manage`; provenance on `statefs_tenant.created_by_membership_id` and `created_by` everywhere else; a passwordless first admin and member (D-A5).
> - Revocation retires the seat and deletes the identity's authenticators **and its unused enrollment tokens** only for kind `application`; revoking is **idempotent** (a repeat answers 200 `already_revoked` and writes nothing) and purging is **explicit** — `DELETE …?purge=true`, refused on a live seat (409, revoke first) and on any seat that is not an application (400). The tenant link survives revocation, and purging is refused (409 `tenants_still_linked`) while any tenant it created still exists, so the ON DELETE SET NULL on that link never actually fires under a live application's tenants (2026-09-13 release review, F6; round three review, §14.1).
> - **Creator-bound targets** (2026-09-13 release review, F1): an application may name — seat, mint onto, or sponsor — only an identity that does not exist yet, or one it created (`statefs_identity.created_by`) **whose every live seat is in a tenant it created**. The second half matters because a credential attaches to the IDENTITY, not the seat: an operator who seats an application-created person into a tenant of their own would otherwise have handed that application a `manage` key into it. `applicationMayNameIdentity`, one rule shared by `ensureIdentity` (seating) and `memberOf` (every mint route: authenticators, enrollment tokens, invitation sponsors).
> - **Seat-bound credentials** (F2): `statefs_authenticator.minted_in_tenant_id` and the same column on `statefs_enrollment_token` — ON DELETE **CASCADE** since the round three review (§14.1) — record the tenant a mint happened THROUGH, stamped by every path (api key, pasted public key, `en_` redemption, `in_` redemption) and NULL for a password or a pre-column row. At `/auth/token`, after `pickMembership`, `clusterCredentialBound` binds a credential to its plane both ways: only a `_cluster`-minted credential enters a `_cluster` seat, and a `_cluster`-minted credential enters nothing else. Tenant-to-tenant is unchanged — a key minted in one tenant still enters every other tenant seat its identity holds. A password on a non-admin `_cluster` seat yields `read` alone.
> - Audit: the "tenant created" and "token issued" log lines carry `jti`, which joins `statefs_token_issue` to the key.
> - The console's `applications` tab (`ui/src/components/ApplicationsPanel.jsx`), assembled from the tenants panel's primitives: register (seat plus first enrollment URL, shown once), keys with fingerprint, scopes and last use, revoke key, revoke application, tenants it created; the tenants view shows "created by".
>
> **Where the build is stricter than the text**
>
> - §6.3 "`?tenant=_cluster` is refused except a GET of its own record": refused outright. No handler answers a self-lookup; the reachable GETs list the whole tenant, so the exception would have handed any `tenant.read` holder the roster of every application.
> - §6.3 "a `_cluster` seat MUST only be created by the operator path or by a cluster seat holding `manage`": only the operator path today, because `?tenant=_cluster` is refused on the seat branch; a `manage`-holding operator seat waits on RFC-0015's person operators.
>
> **Not built**: `sfsadm applications` verbs; delete scopes; a quota on `tenant.create`; the follow-on of §13 (machines as cluster seats). A person an operator seats in `_cluster` passes the node plane on `write` but holds no scope, so cannot list or create tenants until RFC-0015 §3 lands its own scopes.

## Summary

An application that signs people up cannot do so without holding the register token, because the only non-human credential that creates a tenant is the one that evicts a node. This RFC proposes an **application**: a caller proven by **application keys** it registers, allowed a named set of scopes at the cluster plane, and linked to the tenants it creates. It recommends building it as an identity of a new kind, `application`, seated in the reserved `_cluster` tenant that RFC-0015 already decided (Option B), so that its keys are ordinary public-key authenticators, its enrollment is the existing enrollment URL, its proof is the existing signed assertion, its token is the operator token RFC-0015 defines, and its audit is the existing `created_by` and session log. That wins because it shares the parts it has in common with tenant key enrollment (§1's decision) and because it builds the decided D-T3 rather than a second principal beside it. It costs one identity kind, a reserved tenant row, a scope vocabulary on cluster seats, one provenance column, one nonce table, and a bearer branch on the cluster plane.

## 1. Context

**The problem.** The cluster credential is one static token, `X-Cluster-Token`, built from the register token (`cluster/pkg/api/server.go:133`, `clustercred.NewStatic(registerToken)`), checked in constant time by `Static.Verify` (`pkg/clustercred/clustercred.go:55`). `authorizeCluster` is that check and nothing else (`server.go:706`). It gates tenant creation (`handleTenants`, `cluster/pkg/api/identity.go:286`) and node eviction (`DELETE /api/v1/cluster/nodes/{id}`, `server.go:208`, verified by the request at `:552`). On the tenant routes, any request presenting the header is the operator: `tenantActorCap` (`identity.go:172`) hands it to `operatorActor` (`:198`), which answers an actor with `IsAdmin: true` for whatever `?tenant=` names. So a platform that creates tenants, seats their first admins, and mints enrollment tokens must hold the credential that also cordons groups and evicts members. Without that header, tenant creation is 401 for a bearer and for nobody alike.

**Decision (2026-09-13).** A non-human caller proves itself with a public key it registers in the directory, as nodes and query services already register. An operator registers it in the operator console, on a new tab beside the tenants tab. The tenants such a caller creates are linked to it. The parts it has in common with tenant key enrollment (the key store, the enrollment flow, possibly the enrollment URL) are shared components, not copies.

The decision on names (2026-09-13): **application** and **application key**, not "service", because the repo already uses that word for the identity kind `service` (`identity.go:1073`, `validKind`) and for the limited `Service` cluster credential (`server.go:62`).

**As found in code (2026-09-13, `9764aa98`).**

- **Keypair proof exists, for identities.** `POST /auth/token` accepts `{assertion}` (`identity.go:1368`, the branch at `:1400`). An assertion is `{sub, aud, iat, nonce}` signed with Ed25519, pinned to the audience `statefs/token` (`pkg/assertion/assertion.go:23`). `verifyAssertion` (`identity.go:1524`) loads the subject's registered public keys with `PublicKeysOf` and tries each live one through `auth.VerifyAssertion` (`cluster/pkg/auth/assertion.go:22`), which checks the audience and a clock skew on `iat` and the signature. The `nonce` is signed and never remembered: nothing in `cluster/` or `pkg/` stores one, so a captured assertion replays until it ages out of the skew.
- **Enrollment exists, for identities.** An admin mints `en_` tokens (`handleEnrollTokens`, `identity.go:763`) with capabilities bound at mint and narrowed by the host; the host registers its own public key at `POST /auth/enroll` (`:868`); invitations (`in_`) do the same against a policy (`cluster/pkg/api/invitations.go`, [ENROLLMENT.md §7](../../cluster/ENROLLMENT.md)). The enrollment URL names the installation (`publicBase`, `identity.go:1192`).
- **The exchange resolves a seat.** `handleToken` picks a membership by `tenant` (`pickMembership`, `:1495`), builds `auth.Identity{…, TenantSlug, MembershipID, IsAdmin, Caps}` and mints the claims (`:1451`), records the issue in `statefs_token_issue` (`:1471`, `schema.sql:269`), and touches an ephemeral identity's expiry (`:1481`).
- **Kinds and seats.** `validKind` is person, service, agent (`identity.go:1073`); every non-person kind is keys-only (`:1077`); any kind may hold an admin seat (`handleMembers`, `:412`); a new person needs a password (`ensureIdentity`, `:363`). Identities, authenticators, memberships, enrollment tokens, and invitations record `created_by`, an identity (`schema.sql:131`, `:148`, `:174`, `:197`, `:233`); the tenant row records nothing about its creator (`schema.sql:118`).
- **RFC-0015 §3 is decided and not built.** D-T3: operators are identities with a **cluster seat**, a membership in a reserved tenant row `_cluster`; the exchange is `POST /auth/token` with `tenant: _cluster`; the result is an operator token; the cluster plane accepts `Authorization: Bearer <operator token>` beside the machine token; "a service or agent operator enrolls"; "the persons-only rule on `is_admin` is lifted for the cluster seat, so an automation may provision tenants"; a one-shot bootstrap route. No `_cluster` appears in any Go, JSX, or reference document today.
- **The operator console** has two tabs, `cluster` and `tenants` (`ui/src/App.jsx:373`); the tenants panel already has the pieces an applications tab needs: a seat dialog (`ui/src/components/TenantsPanel.jsx:136`), a credential dialog that registers a pasted public key or mints an enrollment URL (`:166`), a member inspector with authenticators and their last use (`:222`), and a capability picker (`:90`).

**Already decided.**

- RFC-0011 §12.1: one identity model for everything that connects: a service identity differs from a person's identity only in its kind; §12.5: the core's own service-to-service plane stays on cluster keys, and derivative products belong to the identity model.
- D-T3 (RFC-0015 §3): cluster seats in `_cluster`, operator tokens from `/auth/token`, the cluster token becomes a machine credential; D-T2: `statefsadm` is the tool for tenants and operators.
- PERMISSIONS §0: rights come from the seat; a credential only narrows; kind carries no rights.
- An earlier identity decision: no hierarchical names, no sponsorship as a source of rights, no identity per session as a requirement. The tenant link this RFC adds is provenance and a confinement rule at the cluster plane; it reaches no namespace.

**Vocabulary.**

- **application** — a non-human caller at the cluster plane that provisions tenants: an identity of kind `application`, seated in `_cluster`, holding no tenant seat and never an admin seat.
- **application key** — a `public_key` authenticator on an application; several may be live so a rotation overlaps; the private half never leaves the application.
- **scope** — a capability on a cluster seat naming one operator verb group: `tenant.create`, `tenant.read`, `member.create`, `enroll.mint`; `manage` on a cluster seat implies all four.
- **cluster seat** — a membership in the reserved tenant `_cluster` (RFC-0015 §3).

## 2. Goals and non-goals

**Goals**

- An operator registers an application and its keys, revokes either, and lists them with fingerprints and last use, from the API and from the console.
- An application proves a key and receives a short-lived token that creates tenants, seats their first members, and mints their enrollment tokens, and can do nothing to nodes, groups, cordons, or evictions.
- Every tenant, member, and enrollment token an application creates records the application; the link survives key rotation.
- An application reaches only the tenants it created unless an operator links it to another.
- A captured assertion cannot be replayed within the skew window.
- Nothing secret travels: the directory holds public keys only.

**Non-goals**

- Replacing the register token for members and the query service (RFC-0015 §3: it stays the machine credential).
- Person operators, console login, and the bootstrap route of RFC-0015 §4. Option B builds the parts of D-T3 an application needs and leaves those where they are; §13.
- Rate limits or quotas on tenant creation; §13.
- Delete verbs for applications (`tenant.delete`, `member.delete`); §13.
- Cross-installation enrollment URLs (a later problem); §13.

## 3. Options considered

### Option A — a separate principal beside nodes

New tables `statefs_application` and `statefs_application_key`, a new exchange route that verifies an application key and mints an application token, a new credential kind in `authorizeCluster`, scopes as a column on the application, provenance as `statefs_tenant.application_id`, and a console tab written for the new tables. The shape the request document sketched.

- **For:** nothing in the identity model changes; an application can never be confused with a member; the tables say exactly what they hold.
- **Against:** a second public-key store, a second enrollment path or none (keys pasted by an operator), a second verifier call site, a second session log or none, a second console for keys; every one of those exists for identities today and would be duplicated. It also builds beside D-T3 rather than building it: a cluster seat for automation is already the decided design, and this would leave two ways to be a machine at the cluster plane.
- **Cost:** two tables, one exchange, one credential branch, one actor branch, a console tab from scratch; roughly twice Option B in the directory and all of it in the console.

### Option B — an identity of kind `application` with a cluster seat (D-T3 built out)

`validKind` gains `application`, keys-only, never an admin seat. The reserved tenant `_cluster` is created by migration and is never routable, listable as a tenant, or deletable. An operator seats an application there (`POST /api/v1/tenant/members?tenant=_cluster`, which exists) and mints it an enrollment token whose capabilities are scopes (`POST /api/v1/tenant/enroll-tokens?tenant=_cluster`, which exists); the application runs `keygen` and `enroll` against the enrollment URL (which exists), and exchanges a signed assertion at `POST /auth/token` with `tenant: _cluster` (which exists) for an operator token whose capabilities are its scopes. The cluster plane accepts that bearer (RFC-0015 §3) and checks a scope per route; the tenant routes gain a cluster-seat branch that reads `?tenant=`, checks the scope, and confines to tenants the seat created. Provenance is `statefs_tenant.created_by_membership_id` plus the existing `created_by` on everything else, because the application is an identity. The console's applications tab is the tenants panel's seat, credential, and inspector pieces pointed at `_cluster` with the application vocabulary.

- **For:** every shared component §1 asks for is shared by construction: one key store, one enrollment flow and URL, one assertion format and verifier, one exchange, one session log, one `created_by`; it builds D-T3's schema and exchange, so person operators later are a kind and a console screen, not a model. Audit is the existing token-issue row and log line.
- **Against:** `_cluster` must be hidden from every tenant listing, routing, and console path, and each miss is a defect; the capability vocabulary grows dotted names that only mean something on a cluster seat; a bearer branch in `authorizeCluster` is a new door on the plane that today has one; a reader of `statefs_membership` must know that one tenant is not a tenant.
- **Cost:** one kind value, one reserved row, one provenance column, one nonce table, the scope names in `normalizeCaps` and `Identity.Can`, a bearer branch in `authorizeCluster` and a cluster-seat branch in `tenantActorCap`, confinement in the tenant list and the operator branch, and a console tab assembled from existing dialogs.

### Option C — several static cluster tokens with scopes — rejected

A second static token, scoped, for the platform. Rejected: a secret travels and sits in the platform's environment, cannot rotate without a redeploy, and proves possession of nothing; the request rules out any secret that travels, and RFC-0011 §12.2's ladder already exists to avoid it.

### Option D — the status quo — rejected

The application keeps the register token. Rejected by §1: a public-facing web API holding the credential that evicts nodes.

### Comparison

| | A separate principal | B identity with a cluster seat |
|---|---|---|
| key store | new table | `statefs_authenticator` |
| enrollment | new, or paste only | `en_` and `in_` tokens, the enrollment URL |
| proof and verifier | new call site over `pkg/assertion` | `verifyAssertion`, unchanged |
| exchange | new route | `/auth/token` with `tenant: _cluster` |
| token | new claim shape | operator token (D-T3) |
| audit | new log | `statefs_token_issue`, `created_by`, `jti` in the log |
| console | from scratch | tenants panel pieces, re-labelled |
| relation to D-T3 | beside it | builds it |
| what it must hide | nothing | `_cluster` everywhere a tenant shows |
| reach, worst case if a check is missed | its scopes | its scopes; never `is_admin`, never a tenant seat |

### Prior art

- **GitHub Apps** are principals with their own keys and scoped installation tokens, distinct from users, and their tokens name the app in the audit log: Option A's shape. GitHub built it because users and apps had different rate limits, permissions models, and lifecycles; ours already share one model by design (RFC-0011 §12).
- **Kubernetes service accounts** are subjects in the same authorization model as users, distinguished by a kind and a namespace, with tokens minted from the same signer and RBAC bound the same way: Option B's shape. That is the model RFC-0011 chose for persons, services, and agents, and D-T3 for operators.
- **SPIFFE** binds a workload's key to an identity in a trust domain, never a secret; the enrollment URL plus keypair is our attestation. Both options keep that.

## 4. Decision

**Option B.** Decided 2026-09-13, with the proposed defaults for §12 Q2 to Q7. An application is an identity of kind `application` with a cluster seat, proven by application keys that are public-key authenticators, allowed scopes as the seat's capabilities, and linked to what it creates by the existing `created_by` plus one column on the tenant. Registered as D-A1 (the model), D-A2 (scopes are cluster-seat capabilities, narrowed at mint, `manage` implying all), D-A3 (confinement to created tenants unless linked by an operator), D-A4 (nonce memory at the verifier for every exchange), and D-A5 (a person created by an application needs no authenticator).

## 5. Rationale

The insight is that the request describes, in different words, the automation operator that D-T3 already decided: a non-person principal seated at the cluster plane, exchanging a signed assertion for a token whose rights come from its seat. What the request adds is real, and is exactly two things: scopes narrower than `manage`, and provenance with confinement. Neither needs a new principal. Every other component the request lists, the key record, rotation with overlapping keys, proof of possession, the audience, expiry, revocation, the audit line, exists for identities and is exercised by the identity smoke on every deploy. Building them again would double the surface that must stay correct, and §1 asks for the opposite.

Assumptions that would change the answer: that applications are few and operator-registered (if applications were self-registering at scale, a dedicated table with quotas would pull toward A); that `_cluster` can be kept out of tenant paths with a handful of guards (if the hidden tenant leaked into listings or routing repeatedly, the separation A buys would be worth its duplication); and that person operators will arrive on the same seat (if they never do, B's investment in D-T3 pays less).

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — in one picture.** A platform holds a private key; the directory holds the public half; the platform exchanges a signature for a short token that creates tenants and nothing else, and every tenant it creates says so.

```mermaid
flowchart TB
  in["an application's signed assertion"] --> dir["directory: cluster seat, scopes, provenance"]
  dir --> out["a tenant, its first admin, an enrollment URL,<br/>each recording the application"]
```

Omits: operators, members, and the data plane, which are unchanged.

**C1 — context.** Omits: the members and the query service, which never see an application.

```mermaid
flowchart TB
  operator["operator<br/>console basic auth or X-Cluster-Token"] -->|"seat an application in _cluster, mint its enrollment URL, revoke"| directory["directory"]
  application["application<br/>private key never leaves"] -->|"POST /auth/enroll (once per key)"| directory
  application -->|"POST /auth/token {assertion, tenant: _cluster}"| directory
  application -->|"Bearer operator token: tenants, members, enroll-tokens"| directory
  directory --- postgres[("Postgres<br/>identity, authenticator, membership,<br/>tenant.created_by_membership_id, assertion_nonce")]
```

**C2 — containers.** Omits: the tenant console, which never shows `_cluster`.

```mermaid
flowchart TB
  subgraph directory["directory (cluster/)"]
    exchange["/auth/token<br/>+ nonce memory [changed]"]
    enroll["/auth/enroll, /api/v1/tenant/enroll-tokens<br/>scopes as caps on _cluster [changed]"]
    plane["authorizeCluster<br/>+ bearer branch, scope per route [changed]"]
    tenantroutes["tenantActorCap<br/>+ cluster-seat branch: ?tenant=, scope, confinement [changed]"]
    store["postgres store<br/>_cluster row, kind application,<br/>tenant.created_by_membership_id, assertion_nonce [changed]"]
    exchange --> store
    enroll --> store
    plane --> store
    tenantroutes --> store
  end
  console["operator console ui/<br/>applications tab [new]"] --> plane
  console --> tenantroutes
```

**C3 — components.** The actor resolution on a tenant route after this RFC.

```mermaid
flowchart TB
  request["request on /api/v1/tenant/*"] --> presented{"X-Cluster-Token presented?"}
  presented -->|"yes"| operator["operatorActor<br/>unchanged: any tenant, IsAdmin"]
  presented -->|"no"| bearer{"bearer claims: tenant == _cluster?"}
  bearer -->|"no"| member["tenant seat actor<br/>unchanged: cap, admin rule"]
  bearer -->|"yes"| seat["clusterSeatActor [new]<br/>?tenant= required · scope for the route ·<br/>confined to tenants created by this seat unless manage"]
```

**C4 — code.** The one hot path the decision turns on: the exchange, with nonce memory, and the scope check that follows.

```mermaid
sequenceDiagram
  participant A as application
  participant T as /auth/token
  participant S as store
  participant C as /api/v1/cluster/tenants
  A->>T: {assertion: sign({sub, aud: statefs/token, iat, nonce}), tenant: _cluster}
  T->>S: PublicKeysOf(sub) → live application keys
  T->>T: VerifyAssertion (audience, skew, signature)
  T->>S: INSERT assertion_nonce (sub, nonce, expires_at = max(now, iat) + skew) ON CONFLICT DO NOTHING
  Note over T,S: zero rows inserted = replay → 401
  T->>S: MembershipsOf(sub) → the _cluster seat
  T->>S: RecordTokenIssue(jti, identity, membership, key, public_key)
  T-->>A: operator token {tenant: _cluster, kind: application, caps: [tenant.create, ...], jti}
  A->>C: POST {slug, display_name, admin} with Bearer
  C->>C: authorizeCluster: bearer with tenant _cluster and cap tenant.create
  C->>S: CreateTenant(slug, display_name, created_by_membership_id = seat)
  C->>S: ensureIdentity(admin, person, password may be empty, created_by = application)
  C-->>A: {tenant (with application), admin}
```

### 6.2 Data and formats

```sql
INSERT INTO statefs_tenant (slug, display_name) VALUES ('_cluster', 'cluster') ON CONFLICT (slug) DO NOTHING;
ALTER TABLE statefs_tenant ADD COLUMN IF NOT EXISTS created_by_membership_id UUID REFERENCES statefs_membership(id) ON DELETE SET NULL;
CREATE TABLE IF NOT EXISTS statefs_assertion_nonce (
    sub        TEXT NOT NULL,
    nonce      TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (sub, nonce)
);
CREATE INDEX IF NOT EXISTS idx_assertion_nonce_expiry ON statefs_assertion_nonce(expires_at);
```

- Every column lands by `ALTER TABLE ... ADD COLUMN IF NOT EXISTS`, never only inside a `CREATE TABLE` (the invitation columns of the change are the lesson).
- `statefs_identity.kind` gains the value `application`; keys-only; `is_admin` is refused for it on any seat.
- The `_cluster` row is reserved: `ListTenants` omits it, `TenantBySlug` answers it only to the cluster-seat and operator paths, the router never pins to it, `DeleteTenant` refuses it, and the tenant console's tenant switcher never offers it.
- Scopes are capabilities on the authenticator and the token as today (`caps TEXT`), with four new names valid only on a `_cluster` seat: `tenant.create`, `tenant.read`, `member.create`, `enroll.mint`. `manage` on a cluster seat implies all four (`Identity.Can`); `read`, `write`, `own` mean what RFC-0015 §3 says for operators and nothing for an application, which is never minted them.
- The application key's fingerprint is the first 8 hex of SHA-256 over the raw public key, the same rule invitations use for usernames (ENROLLMENT.md §7.1).
- The operator token is an acting token whose claims carry `tenant: _cluster`, `kind: application`, the seat's membership id, `is_admin: false`, and `caps` = the key's scopes; `statefs_token_issue` records it unchanged.
- The nonce table holds `(sub, nonce)` for the skew window; the sweeper that retires identities deletes expired rows.

### 6.3 Ports and contracts (normative)

- `validKind` MUST accept `application`; `keysOnly` MUST be true for it; `handleMembers` MUST refuse `is_admin` for it; `handleTenants` MUST refuse `application` as a tenant's first admin.
- A `_cluster` seat MUST only be created by the operator path (`X-Cluster-Token`) or by a cluster seat holding `manage`; never by a tenant admin, never by an invitation.
- `normalizeCaps` MUST accept the four scope names only when the target seat is `_cluster`, and MUST refuse them on any tenant seat. `withinCaps` applies unchanged: a cluster seat mints no scope it does not hold; the operator is unbounded.
- `handleToken` with `tenant: _cluster` MUST answer only for a `_cluster` seat; a tenant seat's assertion MUST NOT yield an operator token, and an application's MUST NOT yield a tenant token (an application has no tenant seat, so `pickMembership` cannot find one).
- `verifyAssertion` MUST insert `(sub, nonce)` with `expires_at = max(now, iat) + assertionSkew` (§14's F4 residual: `now + assertionSkew` alone would let a future-dated, still-within-skew assertion replay after the nonce swept but before the assertion itself went stale) and MUST refuse the assertion when the insert conflicts, for every kind of subject (D-A4).
- `authorizeCluster` MUST accept, beside `X-Cluster-Token`, a bearer whose claims carry `tenant: _cluster`, and each cluster route MUST name the capability it needs: `POST /api/v1/cluster/tenants` needs `tenant.create`; `GET /api/v1/cluster/tenants` needs `tenant.read` and MUST answer only tenants whose `created_by_membership_id` is the seat, unless the seat holds `manage`; `PATCH /api/v1/cluster/tenants/{slug}` (§16.2a, added 2026-09-15) needs `tenant.create` and the same creator confinement, and is refused on `_cluster` for every caller; every node, group, cordon, eviction, telemetry, or namespace-across-tenants route needs `write` or `manage`, so an application answers 403 there.
- `tenantActorCap` MUST route a bearer with `tenant: _cluster` to a cluster-seat actor that requires `?tenant=`, checks `member.create` for `POST /api/v1/tenant/members` and `enroll.mint` for `POST /api/v1/tenant/enroll-tokens` and `POST /api/v1/tenant/invitations`, and refuses 403 when the named tenant's `created_by_membership_id` is not the seat, unless the seat holds `manage`. `?tenant=_cluster` is refused on that branch except for `GET` of its own record.
- `CreateTenant` MUST record `created_by_membership_id` when the actor is a cluster seat and NULL for the operator; `ensureIdentity` MUST allow a new person without a password when the actor is a cluster seat (D-A5 in §12 Q5, proposed), recording `created_by` = the application's identity.
- Revoking an application MUST delete its authenticators and stamp `retired_at` on its seat, and MUST NOT touch the tenants it created or their link.
- The console's applications tab MUST never request, display, or store a private key.

### 6.4 State and concurrency

- No new locks. The nonce insert is one statement under the primary key; two directory instances racing the same replay resolve at Postgres.
- A revoked key's live tokens age out within the acting token TTL, as today (RFC-0011 §12.2); deleting the seat ends future exchanges immediately.
- `_cluster` is created by the migration that runs at every directory boot; a second instance booting concurrently hits `ON CONFLICT DO NOTHING`.

## 7. Invariants and failure modes

**Invariants**

- **I-1** An application holds no tenant seat and never `is_admin`; its reach is exactly its scopes on the tenants it created.
- **I-2** No secret travels: the directory stores public keys and hashes only; the enrollment token is single-use or policy-bound as today.
- **I-3** A tenant's link names a seat, never a key, so rotation and revocation of keys change no link.
- **I-4** The cluster token's behaviour is unchanged on every route.
- **I-5** An assertion is accepted at most once per `(sub, nonce)` within the skew window.
- **I-6** `_cluster` is never routable, never listed as a tenant, never deletable.

**Scenarios**

- **S1 — sign-up.** A sign-up application holds a key enrolled on application `signup`; it exchanges for an operator token, creates tenant `acme` with its first admin (no password, created by the application), mints an enrollment URL in `acme` for the person's machine. The tenant row carries the application's seat; the identity rows carry `created_by`. I-1, I-3.
- **S2 — the platform is compromised.** The attacker holds the private key. They can create tenants and administer the ones the application created; they cannot list other tenants, touch nodes, or evict. An operator revokes the key; the token ages out within its TTL. I-1, I-4.
- **S3 — rotation.** The operator enrolls a second key on the application; both verify; the old one is revoked after the platform switched. No tenant link changes. I-3.
- **S4 — replay.** A captured assertion is presented a second time within the skew: the nonce insert conflicts, 401. I-5.
- **S5 — a tenant seat tries the cluster plane.** A tenant admin's assertion at `tenant: _cluster`: no such membership, 400 "choose a tenant" lists only its tenants. An application's assertion at a tenant: same. I-1.
- **S6 — the operator.** `X-Cluster-Token` on any route behaves exactly as before, including `?tenant=` on any tenant. I-4.
- **S7 — an application revoked with tenants.** Authenticators deleted, seat retired; the tenants remain with their link, administered by operators until an operator links another application (Q6).
- **S8 — a listing leaks `_cluster`.** `GET /api/v1/cluster/tenants` with the cluster token, the tenant console's switcher, `find`: each omits it; the test in §9 walks every tenant-listing path. I-6.

## 8. Cross-cutting considerations

- **Durability and recovery:** none on the data path; all state is directory rows in Postgres, migrated idempotently.
- **Replication and consistency:** none; members never see applications, tokens, or `_cluster`.
- **Compatibility:** additive, including the §14 review's backfill: a new kind value, a reserved row, a column with `SET NULL`, a table, and (2026-09-13) an idempotent `UPDATE` that stamps `_cluster` onto an application's own NULL `minted_in_tenant_id` rows, never a person's; an old console ignores the kind; an old directory refuses the kind at `validKind`. Rollback leaves the rows in place and unused. The register token is unchanged.
- **Security and tenancy:** a new door on the cluster plane, a bearer with `tenant: _cluster`, gated by scope per route and by confinement; `_cluster` must be hidden from tenant paths (I-6). The scope names cannot be minted on a tenant seat. Every permission change extends `permissions_matrix_test.go` with application actors.
- **Operability:** the token-issue log and the "token issued" line name the application and the key; tenant creation logs the application; the console shows keys with fingerprint and last use, and each tenant's creating application. An operator revokes a key or the application from the tab.
- **Performance and resources:** one insert per exchange (the nonce) and one index; nothing on any hot path.

## 9. Test plan

- **Oracles:** `TestApplicationKindIsKeysOnlyAndNeverAdmin`; `TestClusterSeatOnlyByOperator`; `TestScopesMintOnlyOnClusterSeat`; `TestApplicationExchangeYieldsOperatorToken`; `TestTenantAssertionRefusedAtCluster` and its reverse; `TestAssertionNonceReplayRefused` (for a tenant identity too); `TestApplicationTokenCreatesTenantWithLink`; `TestApplicationRefusedOnNodeEviction`; `TestApplicationConfinedToOwnTenants`; `TestManageScopeReachesAnyTenant`; `TestRevokedKeyRefused`; `TestClusterTenantNeverListedRoutedOrDeleted`; new rows in `permissions_matrix_test.go` for an application with each scope set, a revoked one, and a foreign one.
- **Drills:** the identity smoke (not in this repository) gains an application chapter: operator seats an application, mints its enrollment URL, the application enrolls and exchanges, creates a tenant and seats an admin, is refused on eviction and on another tenant, is revoked and refused. Runs on kind like the rest.
- **Gate:** none: not a phase exit.

## 10. Delivery

1. Store and schema: the `_cluster` row, the kind, the tenant column, the nonce table, `TenantsCreatedBy`. Oracles: the store tests.
2. Exchange and plane: scopes in `normalizeCaps` and `Identity.Can`, `tenant: _cluster` at `handleToken`, nonce memory in `verifyAssertion`, the bearer branch and per-route capability in `authorizeCluster`. Oracles: exchange and plane tests, the matrix rows.
3. Tenant routes: the cluster-seat actor, provenance on create, confinement on `?tenant=` and on the tenant list, the passwordless person. Oracles: the confinement and link tests.
4. Console: the applications tab from the tenants panel's dialogs; `ui` builds; verified by screenshot on the kind rig.
5. Smoke chapter, then the docs: RFC-0011 §16 amendment, RFC-0015 §3 status, PERMISSIONS.md rows, ENROLLMENT.md §9, the glossary, decisions D-A1 to D-A4.

## 11. Consequences

- D-T3 becomes partly built: the `_cluster` seat, operator tokens by assertion, and the bearer door exist; person operators and the console login remain RFC-0015's §7 steps 1 and 2.
- The capability vocabulary has two families: the tenant seat's four words and the cluster seat's scopes. `normalizeCaps` becomes seat-aware.
- Every tenant-listing path carries a guard for `_cluster`; a new one that forgets it is a defect the matrix test must catch.
- The tenant console and the SDKs need nothing; applications live only at the cluster plane.

## 12. Open questions

- **Q1.** The names. **Verdict (2026-09-13):** application and application key.
- **Q2.** Proof of possession: the existing `/auth/token` with `tenant: _cluster` (Option B) or a separate route. Proposed: the existing exchange; the seat, not the audience, separates the planes (§6.3).
  **Verdict (2026-09-13):** the existing exchange, with §4.
- **Q3.** Confinement: proposed as D-A3, confined to created tenants, with an operator-added link as the only widening (the console's tenant view offers "link an application").
  **Verdict (2026-09-13):** as proposed.
- **Q4.** Replay: proposed as D-A4, nonce memory for every exchange, not only applications.
  **Verdict (2026-09-13):** as proposed.
- **Q5.** A person created by an application signs in through an identity provider and has no password. Proposed (D-A5): allow a person with no authenticator when a cluster seat creates it, recorded by `created_by`; no generated password.
  **Verdict (2026-09-13):** as proposed.
- **Q6.** Revocation with tenants: proposed as never refused; tenants keep the link as history and are operator-only until re-linked.
  **Verdict (2026-09-13):** as proposed.
- **Q7.** Should an application's scopes be a fixed set per application (on the seat) rather than per key (on the authenticator, as capabilities are today)? Proposed: per key, as today, so a narrower key for a staging deployment is one mint away; the seat's ceiling is what an operator minted.
  **Verdict (2026-09-13):** as proposed.

## 13. Future work

- Person operators, console login, and the bootstrap route — RFC-0015 §7 steps 1, 2, 4; revisit when the console's basic auth is retired.
- `tenant.delete` and `member.delete` scopes — when the platform needs to remove what it created.
- A quota per application on `tenant.create` — when a second application exists or the first is public-facing.
- `sfsadm applications` verbs — with the console tab or after it.
- Enrollment URLs across installations and shared enrollment for applications (a later problem) — with the multi-installation context work of RFC-0014.
- **Machines as keypair-proven principals on the same seat** — the query service holds the limited `Service` token today (`query/cmd/statefs-query/main.go:35`, `CLUSTER_TOKEN` from the chart's `query.clusterToken`, which the directory receives as `CLUSTER_SERVICE_TOKEN` and gates to the read plane and `/auth/introspect`, `cluster/pkg/api/server.go:62`), and members hold the register token; both are static shared secrets behind the `clustercred` port. Problem: the query service does not hold the broad credential, but its token is static. Once applications exist, a query pod or a member could enroll a key on a `_cluster` seat whose scopes are `read` and `introspect`, and the static tokens retire; that is service enrollment on the same pattern as applications, and RFC-0015 §3's "the cluster token becomes a machine credential" becomes "a machine is a cluster seat". Tracked here; revisit after this RFC ships.

## Appendix

None.

## 14. Amendment — creator-bound targets and seat-bound credentials (2026-09-13)

- **Decision:** Adopted 2026-09-13 as the fix for two defects a release
  review of the change found before the v0.5.20 release; the rules are the amendment's own defaults under the
  spec-then-proceed rule.
- **Build:** ✅ built 2026-09-13 on `identity/applications-hardening`.
- **Decisions:** D-A6, D-A7.

**The two defects.** Both came from one fact §6 stated and did not draw
the consequence of: a credential attaches to the identity, never to the
seat it was minted for, and an identity is global across tenants.

1. An application could seat an *existing* person, say another tenant's
   admin, into a tenant it created, mint that person a `manage`
   enrollment token (`withinCaps` is unbounded on the application's own
   tenants, §10.13 Q7), redeem the token with its own keypair, and
   exchange as that person into every tenant they administer.
2. A person the operator seats non-admin in `_cluster` who is admin in
   some tenant could mint themselves a `manage` api key there and
   exchange it with `tenant: _cluster` into an unconfined cluster seat,
   because the key's capabilities travel with the identity into any seat.

**D-A6 — an application may name only identities it owns entirely.** On
every route where a cluster-seat actor names a username (a tenant's first
admin, seating a member, minting an enrollment token or a key, naming an
invitation's sponsor), the identity must not exist yet, or must have
`created_by` = the application's identity **and** hold no live seat in
any tenant the application did not create. The operator and a cluster
seat holding `manage` are not narrowed — `confinedApplication` (a cluster
seat that does NOT hold `manage`) is the one predicate `confinedTenant`
and `applicationMayNameIdentity` both gate on, so the two rules cannot
drift apart (a second-review defect: the first pass narrowed EVERY
cluster seat, including the `manage`-holding RFC-0015 operator seat
`confinedTenant` already admits everywhere). An identity the operator
later seats elsewhere therefore leaves the application's reach; the
application can no longer mint it anything.
(`applicationMayNameIdentity`, `seatedOnlyInTenantsOf`, `confinedApplication`,
`cluster/pkg/api/identity.go`; `TestApplicationCannotTouchIdentitiesItDidNotCreate`,
`TestApplicationCannotMintOntoAnIdentitySeatedElsewhere`,
`TestManageClusterSeatMayNameExistingIdentities`.)

> **Replaced 2026-12-20.** A credential now signs in only to the tenant
> where it was made. There is no tenant family: not between two operator
> tenants, and not between two tenants of one application. Passwords record
> their tenant too. The rule as built is
> [PERMISSIONS.md §1b](../../cluster/PERMISSIONS.md#1b-a-credential-acts-in-the-tenant-where-it-was-made).
> The text below is the decision of 2026-09-13.

**D-A7 — a credential is bound to the plane it was minted on, AND to the
tenant FAMILY it was minted in.** Every authenticator and enrollment
token records `minted_in_tenant_id` (the tenant the mint happened in; an
`en_` redemption copies the token's, an `in_` redemption stamps the
invitation's tenant; passwords and rows from before the column are
NULL). At the exchange: a seat in `_cluster` accepts only a credential
minted through `?tenant=_cluster`, and a credential minted there never
enters a tenant seat. Outbound into an ordinary tenant seat, the
credential's minted tenant and the picked seat's tenant must share a
creator — both operator-created (nil), or created by the SAME cluster
seat — closing a second-review residual: D-A6 only bounds the mint,
never the later exchange, so an application could mint a credential onto
its own person while that person is seated only in the application's own
tenants (D-A6 satisfied), and the operator could then seat that same
person into an operator tenant, and the credential — attached to the
identity, not the seat it was minted for — would follow them in. Within
one family, reach is unchanged: a key minted in one tenant an application
created still enters every OTHER tenant that same application created
(and, symmetrically, one operator tenant still reaches another), which
the identity smoke's "one identity in two tenants" oracle relies on. A
password exchanged into a non-admin `_cluster` seat carries `read` only
(RFC-0015 §3's "see everything"). Needs no extra store call: the family
data — `Membership.TenantCreatedByMembershipID`, and each credential
reader's `MintedInTenantSlug`/`MintedInTenantCreatedByMembershipID` — rides
on the rows the exchange already reads.
The rule itself is a PURE predicate over those five values
(`credentialEntersSeat`), so the whole truth table is asserted directly
rather than only through exchanges that each have to stage a database to
reach one row; `clusterCredentialBound` is the HTTP skin over it and
writes the single 401 every branch shares, so a refusal never says WHICH
way the credential was out of bounds.
(`credentialEntersSeat`, `clusterSeatAcceptsCredential`,
`tenantSeatAcceptsCredential`, `sameTenantFamily`,
`clusterCredentialBound`, `exchangeCaps`;
`TestCredentialEntersSeat` and `TestSameTenantFamily` (the truth table),
`TestMintedInTenantFamilyRoundTrips` (the store's own LEFT JOIN, which
the api-package fake only mirrors),
`TestKeyMintedInATenantNeverEntersCluster`,
`TestClusterMintedKeyNeverEntersATenantSeat`,
`TestLegacyKeyWithoutMintTenantNeverEntersCluster`,
`TestTenantMintedKeyStillEntersASecondTenantSeat`,
`TestApplicationMintedKeyNeverEntersAnOperatorTenant`,
`TestOperatorMintedKeyStillEntersASecondOperatorTenant`.)

`ConsumeEnrollmentToken` is deliberately NOT widened with the family
data: an `en_` redemption only copies the stamp onto the authenticator it
creates, and the family is recomputed from THAT authenticator at its own
next exchange, so nothing would ever read it there.

**Upgrade note.** A non-admin person seated in `_cluster` before this
release loses the node plane the moment it deploys (`exchangeCaps`
narrows a non-admin `_cluster` password to `read`, closing this
amendment's second defect) and must be re-seated as admin or given
scopes explicitly.

A backfill (schema.sql) stamps `_cluster` onto `minted_in_tenant_id`
where it is NULL for authenticators and enrollment tokens whose identity
is kind `application`: applications are seated only in `_cluster` by
construction, so for them alone the stamp is unambiguous. A person's key
minted before the column existed is left untouched — NULL there is
genuinely ambiguous and needs a re-mint, not a guess.

**Also closed by the same change**, each with a named test: tenant
delete needs `manage` on a cluster seat (`authorizeClusterScope` with
`auth.CapManage`, folded in from a dedicated `authorizeClusterManage` in
the §14 review's second pass — one manage door, not two); the
nonce is remembered until `max(now, iat) + skew`, so a future-dated
assertion cannot replay after the sweep; nothing is minted onto a retired
seat (`liveMember`, on every mint site including password reset); a
repeated DELETE is an idempotent revoke and purge needs an explicit
`?purge=`, parsed as a boolean (`purgeFlag`, `strconv.ParseBool`, so `1`
purges like `true` and `yes` is a 400) rather than compared to the
literal `"true"`, and which is 409 on a live application and 400 on any
other seat; `CreateTenant` is one `INSERT … RETURNING`, so a tenant
cannot exist without the handler's unwind; a `_cluster` bearer is never a
tenant for namespaces (create, enrich, find, ticket, query-route
resolution refuse it) — `namespaceWritePlane` is the one door that says
so, and `bearerCan`'s unreachable second copy of the check is gone; every
`/auth/token` call must carry a freshly signed assertion; the tenants
route authenticates before it checks that identity is enabled; an index
on `statefs_tenant.created_by_membership_id`.

Two status codes were also corrected. `ensureIdentity`'s two caller-fault
refusals are sentinels `conflictStatus` maps (`errIdentityKindMismatch` →
409, `errPersonNeedsPassword` → 400) rather than bare strings that fell
through to a 500 for a request that was wrong, never the server
(`TestEnsureIdentityRefusalsAreCallerFaults`, which also pins that the
tenant unwind still runs on each). And the two cluster doors now agree on
what they mean: 401 for a credential the door does not recognize (absent,
unparseable, or a bearer seated outside `_cluster`), 403 for a valid
cluster seat that simply holds too little — `authorizeCluster` used to
collapse both onto 401, telling a valid operator seat its own token was
invalid (`TestClusterDoorsAgreeOnWhatIsAbsentAndWhatIsShort`).

**Consequences.** §6.3's "an application's reach is exactly its scopes"
now holds against the two paths that went around it. Two more columns on
the queries the exchange already runs — one LEFT JOIN each, no extra
round trip, and one store call FEWER than before (the old
`TenantBySlug(_cluster)` lookup on the outbound path is gone). The
status-as-built note at the top is superseded where this section says
otherwise.

## 14.1 Round three (2026-09-13, the change)

A third pass over the §14 amendment, each item a defect in shipped
behavior with a test that fails without the fix
(`cluster/pkg/api/applications_round3_test.go`).

1. **Purging an application dropped the D-A7 fence.**
   `statefs_tenant.created_by_membership_id` is ON DELETE SET NULL, so
   purging a seat that still had tenants moved every one of them into the
   OPERATOR family (`sameTenantFamily(nil, nil)` is true) while the
   credentials that application had already minted onto people in those
   tenants stayed alive — revoke only deletes the application's OWN
   authenticators. Purge is now refused (409 `tenants_still_linked`)
   while any tenant still links to the seat; delete those tenants first
   (`purgeApplication`).
2. **`minted_in_tenant_id` is ON DELETE CASCADE, not SET NULL.**
   `tenantSeatAcceptsCredential` reads a NULL stamp as a legacy,
   unconfined mint, so deleting a tenant UNCONFINED every credential
   minted through it instead of ending it. A credential now dies with
   the tenant it was minted in (`schema.sql`, idempotent DO block).
3. **Revoking deletes unused enrollment tokens**, in the same
   transaction as the retire, and the ephemeral sweeper does the same in
   the same statement — an `en_` token minted before revocation still
   redeemed into a fresh key afterwards (`RetireMembership`,
   `RetireExpiredIdentities`).
4. **An invitation an application mints carries its `created_by`
   forward** onto the identity that redeems it, so D-A6 rule 1 admits an
   agent that application invited into being. An operator-minted
   invitation still leaves NULL (`RedeemInvitation`).
5. **`?tenant=_cluster` is refused on the namespace write plane**, not
   only for a bearer whose own claims say `_cluster`: the operator's
   plain query string reached `stampOwnership` and stamped the reserved
   row as a namespace owner. Refused in `namespaceWritePlane`, before
   anything is pinned or scoped, with `stampOwnership` keeping the same
   rule as its inner guard.
6. **Every write route refuses a RETIRED seat through one door.**
   `memberOf`/`selfOrAdmin` take `liveSeatOnly`/`anySeat`; the
   hand-placed `liveMember` calls are gone, and the two routes that never
   had one — `PATCH …/members/{name}` and `POST /api/v1/tenant/grants` —
   now 404 instead of quietly writing.
7. **D-A6's 403 is decided before the kind check**, so a confined
   application naming a foreign identity never learns its kind from a
   409 (`ensureIdentity`).
8. **`?purge=` present but empty is a 400**, never read as absent
   (`purgeFlag`). A repeated `?purge=` takes the first value.
9. **`create_only: true` on `POST /api/v1/tenant/members`** refuses
   (409 `identity_exists`) rather than reusing a same-named identity —
   an application's request. It discloses nothing D-A6's own 403-vs-200 did
   not already, and the refusal body names no other detail.
10. **Creating an EXISTING namespace is never a takeover.**
    `handleNamespaceCreate` resolved an existing pin and then rewrote its
    scope (`SetScope`, merge=false), tenant and owner
    (`SetNamespaceOwner`), so any bearer holding `write` in any tenant
    could claim another tenant's namespace by naming it. Now: the owning
    tenant gets 200 with the record unchanged (creates stay idempotent;
    re-scoping is `PATCH`), everyone else 403, and the operator's create
    is idempotent rather than a restamp (`reuseExistingNamespace`;
    PERMISSIONS §5.1).
11. **One migrator at a time.** Item 2's constraint swap takes exclusive
    locks on two tables, and two directory replicas migrating together
    (a rolling deploy with surge; two test packages against one
    database) took them in different orders and deadlocked each other
    on the first run. `schema.sql` now opens with a transaction-scoped
    advisory lock, so the second migrator waits for the first to commit
    and then finds every IF NOT EXISTS satisfied. Found by the full test
    run on this branch, 2026-09-13.

**Upgrade note (round three).** Two behaviors change for data that
already exists. Deleting a tenant now deletes every credential minted
through it, including a member's key that also reached sibling tenants
of the same family — those must be re-minted. And an application whose
tenants still exist can no longer be purged in one step: revoke, delete
its tenants, then purge.

## 15. Amendment — application routes, member CORS, find by grant (2026-09-13)

- **Decision:** Proposed 2026-09-13, from three requests by an application
  integration (agreed in principle, the route contract published). D-A8,
  D-A9, D-A10 were recommendations until decided; the route shapes in D-A8
  are the published contract and are treated as settled.
  **D-A9 amended 2026-09-13** (same day, after the build started): each
  application keeps its own origin list and manages it itself; there is no
  single operator-wide list. See §15.5.
- **Build:** ✅ built on `identity/application-routes`
  (`cluster/pkg/api/applicationroutes_test.go`, `applicationorigins_test.go`,
  `cluster/pkg/postgres/applicationroutes_test.go`,
  `cluster/pkg/postgres/migrate_concurrent_test.go`, `node/cors_test.go`,
  `node/cmd/statefs-member/index_routes_test.go`, `node/settings_test.go`).
  The correction pass over that build closed D-A9's disclosed index-route
  gap (one shared `ticketGate`), made revoke and purge actually bump the
  settings epoch, gave a tenant of an origin-less application its own
  (empty) entry rather than the union as its fallback, put `Vary: Origin`
  on every member response and took the wildcard opt-in off the member
  entirely, normalised the stored origins, and fixed the migration
  deadlock at its source.
- **Decisions:** D-A8 (three more rows in the closed route table, and the
  door that matches them), D-A9 (CORS on the member data plane, amended to
  an application-owned, per-application origin list plus a per-tenant
  "tighter check"), D-A10 (a non-admin seat's find answers only what it
  may open).
- **Verified against:** commit `f416332a`, 2026-09-13.

### 15.1 The problem

An application can create a tenant, seat its agents, and mint their
enrollment URLs, and then cannot manage a single thing it created: the
closed route table `clusterSeatRoutes` (`cluster/pkg/api/identity.go:264`)
holds five rows — the members and invitations GETs, the members POST, the
enroll-tokens POST, the invitations POST — so un-seating an agent, listing
or revoking its key, and granting it a namespace are each 403 for the very
seat that created it, and the operator (`X-Cluster-Token`, the credential
that also evicts nodes) is the only caller that can finish the job; worse,
the three routes the integration needs are exactly the three whose mux
patterns carry a path variable (`DELETE /api/v1/tenant/members/{name}`,
`cluster/pkg/api/server.go:168`; `DELETE /api/v1/tenant/authenticators/{id}`,
`:172`), while `clusterScopeFor` keys the table on the literal
`r.Method+" "+r.URL.Path` (`identity.go:276`), so adding a row for a
variable route would silently never match. Second, a browser at
`https://app.example.com` cannot read a member at all: `apiHandler`
(`node/cmd/statefs-member/main.go:319`) mounts the data plane bare — no
`Access-Control` header appears anywhere under `node/` — while the
directory has had an allowlist since it had a console
(`Server.cors`, `cluster/pkg/api/server.go:301`; `CLUSTER_CORS_ORIGINS`,
`cluster/pkg/config/config.go:73`), so every portal read has to be proxied
through something that is not statefs. Third, `find` leaks: `findByName`
walls the search to the acting seat's tenant and nothing further
(`cluster/pkg/api/namespaces.go:707`, `:715`) and the store matches on
`tenant_id` alone (`FindByName`, `cluster/pkg/postgres/scopes.go:202`), so a
non-admin seat searching `?q=` reads back the display names of every
namespace in the tenant, including the ones `handleTicket` would refuse it a
ticket for a line later (`identity.go:2666`); `?owner=` is a filter inside
that wall, not a fence around it.

### 15.2 The requests

An application integration made three requests on 2026-09-13 (agreed in
principle):

- **S1** — open the routes an application needs to manage its own agents:
  remove one, list and revoke its key, register a key it holds the private
  half of, grant and revoke a namespace. Confine them as everything else is
  confined: only tenants it created, only identities it created.
- **S2** — the portal is a browser. `https://app.example.com` must reach a
  member directly: GET, POST, the preflight, the ticket headers and
  `X-Durability`.
- **S3** — search returns only what the caller can open. A seat that holds
  one grant in a tenant of a thousand namespaces sees one name, not a
  thousand.

No new scope was asked for and none is proposed: re-minting the
integration's key to add a scope is a cost they declined, so the seven new
rows reuse the four scopes D-A2 already defines. PATCH on a member, the
password routes, `?purge`, and every route touching `_cluster` stay closed.

### 15.3 As found in code (2026-09-13, `f416332a`)

- **The door matches literal paths.** `clusterScopeFor` looks the request up
  as `r.Method+" "+r.URL.Path` (`identity.go:275`), which is the concrete
  path (`/api/v1/tenant/members/agent-7`), never the registered pattern.
  Every one of the five rows in the table today happens to be a fixed path,
  so nothing has exercised the difference.
- **`selfOrAdmin` has no branch for a cluster seat.** Naming another
  member's credentials requires `!a.operator && (!a.IsAdmin || !a.Can(manage))`
  to be false (`identity.go:539`). An application is never `IsAdmin` and
  never holds `manage` (I-1), so `GET`/`POST`/`DELETE` on
  `/api/v1/tenant/authenticators` for its own agent would answer 403 even
  with the route open.
- **`handleGrants` has the same shape.** `admin := a.operator || (a.IsAdmin && a.Can(auth.CapManage))`
  (`identity.go:1819`); a non-admin falls to `grantsOnMine` on GET and to
  `ownsNamespace` on POST/DELETE. An application owns no namespace in the
  tenant it created, so all three branches refuse it.
- **`withinCaps` already admits it.** A cluster seat acting on a tenant that
  is not `_cluster` is unbounded at mint (`identity.go:1959`), recorded
  deliberately in §14: a scope vocabulary has no `read`/`write`/`own` member
  to compare against, so an application minting a credential for its agent
  could otherwise grant it nothing at all. Opening the authenticators POST
  therefore needs no cap change — the real gate is `confinedTenant` plus
  D-A6.
- **Removing a seat leaves credentials behind.** `RemoveMembership`
  (`cluster/pkg/postgres/identity.go:438`) deletes the membership row and
  nothing else. Grants die with it — `statefs_grant.membership_id` is
  `ON DELETE CASCADE` (`cluster/pkg/postgres/schema.sql:194`) — but
  `minted_in_tenant_id` cascades from the **tenant**, not the membership
  (`schema.sql:396`), so every credential the application minted for that
  agent in that tenant stays live and, under D-A7's family rule, still
  enters every sibling tenant the same application created.
- **Duplicate keys already answer 409.** `uq_authenticator_material` on
  `(kind, material)` (`schema.sql:175`) maps through `conflictOr` to
  `postgres.ErrConflict` (`cluster/pkg/postgres/identity.go:150`) and
  `conflictStatus` to 409 (`identity.go:447`). No new code.
- **D-A6 runs inside `memberOf`.** `applicationMayNameIdentity`
  (`identity.go:812`) is called from `memberOf` (`identity.go:491`) before
  the membership lookup, so every route that resolves a username through
  `memberOf` or `selfOrAdmin` inherits the target rule by opening, with no
  per-route check to remember.
- **The member has no CORS and no knob.** `apiHandler`
  (`node/cmd/statefs-member/main.go:319`) returns the bare mux, mounted at
  `main.go:212`. The ticket headers are `X-Statefs-Ticket`, `X-Statefs-TS`,
  `X-Statefs-Nonce`, `X-Statefs-MAC` (`pkg/ticket/ticket.go:171`-`:174`) and
  the durability override is `X-Durability` (`main.go:376`).
- **The settings pull is kicked, never timed.** `settingsLoop` runs on a
  kick from registration and from a heartbeat ack whose `settings_version`
  moved (`node/settings.go:99`, `:141`); `GroupSettings` carries
  `NodeID`, `SettingsVersion`, `Namespaces`
  (`cluster/pkg/cluster/types.go:212`) and the version comes from the
  group's own rows (`NamespaceSettingsByNode`, `cluster/pkg/api/settings.go:34`).
  A directory-level setting that changed would therefore move no version
  and reach no member until it re-registered — the one real obstacle in
  D-A9, and what the settings epoch below exists to remove.
- **Tickets already draw the line find does not.** `handleTicket` admits the
  owner, any admin, a sponsor, a grant holder, and any seat when the pin is
  unowned (`identity.go:2650`-`:2686`). That set is exactly what D-A10 makes
  find answer.

### 15.4 D-A8 — three more route rows, matched by pattern, confined unchanged

**The rows.** `clusterSeatRoutes` gains seven entries. No new scope: each
reuses one of D-A2's four.

| Route (mux pattern) | Scope | Answer |
|---|---|---|
| `DELETE /api/v1/tenant/members/{name}?tenant=<slug>` | `member.create` | 200 `{"removed": "<username>"}` |
| `GET /api/v1/tenant/authenticators?tenant=<slug>&username=<u>` | `tenant.read` | 200 `{"authenticators": [...]}` — `id`, `kind`, `alg`, `caps`, `key_prefix`, `fingerprint`, `label`, `created_at`, `expires_at`, `last_used_at`, unchanged from today's shape |
| `POST /api/v1/tenant/authenticators?tenant=<slug>` | `enroll.mint` | 200 `{"authenticator": {...}}`; 409 on a key already registered anywhere |
| `DELETE /api/v1/tenant/authenticators/{id}?tenant=<slug>&username=<u>` | `enroll.mint` | 200 `{"revoked": "<id>"}` |
| `GET /api/v1/tenant/grants?tenant=<slug>[&namespace=<ns>][&username=<u>]` | `tenant.read` | 200 `{"grants": [...]}` |
| `POST /api/v1/tenant/grants?tenant=<slug>` | `member.create` | 200 `{"granted": {...}}` |
| `DELETE /api/v1/tenant/grants?tenant=<slug>&username=<u>&namespace=<ns>` | `member.create` | 200 `{"revoked": {...}}` |

The POST body for authenticators is `{username, kind: "public_key",
public_key, alg?, label?, caps?, expires_days?}`; `caps` narrow **within the
tenant vocabulary** (`read`, `write`, `own`) and the four scope names are
refused there, because the target seat is not `_cluster`
(`normalizeCaps(caps, clusterSeat=false)`). The credential is stamped
`minted_in_tenant_id = <this tenant>` by the path that already does it
(`mintedInTenant`, D-A7), so it never leaves the application's family. The
POST body for grants is `{username, namespace, access}` with `access` one of
`read`, `write`, and the namespace must be owned by the tenant named in
`?tenant=` — the check `handleGrants` already runs against
`NamespaceOwner`.

**The target rule, restated once.** Every username a confined cluster seat
names on any of these seven routes passes D-A6 unchanged: the identity must
not exist yet, or must carry `created_by` = this application **and** hold no
live seat in any tenant this application did not create
(`applicationMayNameIdentity`, `seatedOnlyInTenantsOf`). All seven resolve
their username through `memberOf` or `selfOrAdmin`, both of which already
call it, so opening a route adds no second copy of the rule and cannot drift
from it. The ordering that follows is deliberate and unchanged: an identity
nobody has ever created answers 404 `unknown identity`; one this application
may not name answers 403 before its kind is read (§14.1 item 7); one it may
name but that holds no seat in this tenant answers 404 `not a member of this
tenant`. A person the application merely *seated* — created by somebody
else — is therefore 403 on every one of the seven, which is the integration's
own stated expectation.

**The door.** `clusterScopeFor` keys on `r.Pattern` — the registered
`ServeMux` pattern — instead of `r.URL.Path`, and the table's keys become
those patterns verbatim. Two consequences worth naming. A handler reached
without being routed by the mux has an empty `r.Pattern`, so the lookup
misses and the caller is refused: the door fails **closed**, which is the
property the closed table exists for, and it means every unit test of these
rules must drive the real mux rather than calling the handler directly.
And the five existing rows change spelling only where the pattern differs
from the path, which for those five it does not.

**What does not open.** `PATCH /api/v1/tenant/members/{name}` (an
application never flips `is_admin`), `POST /api/v1/tenant/members/{name}/password`
(D-A5: identities an application creates have no password), the graph and
sessions listings, every namespace route, and anything with
`?tenant=_cluster` — `confinedTenant` refuses that slug outright before any
of this is reached (`identity.go:325`). `?purge=` needs no new rule: purge
is already 400 on any seat that is not an application (`removeMember`), and
since applications are seated only in `_cluster` and `_cluster` is refused
here, a confined cluster seat can never reach an application seat at all.

**Two supporting changes the rows require.**

1. **A confined cluster seat is the admin of a tenant it created.** Both
   `selfOrAdmin` (`identity.go:539`) and `handleGrants` (`identity.go:1819`)
   ask the same question in two spellings; both become one predicate,
   `tenantAdminPower(a)` = `a.operator || (a.IsAdmin && a.Can(auth.CapManage)) || a.clusterSeated()`.
   The third term is safe precisely because it is never reached without
   `clusterSeatActor` having already resolved `?tenant=` through
   `confinedTenant` (a tenant this seat created, or `manage`) and
   `clusterScopeFor` having already named the scope this route needs — and
   because D-A6 still bounds *whom* it may name inside that tenant. It is
   one predicate for the same reason `confinedApplication` is: so the two
   call sites cannot drift.
2. **Removing a seat takes the credentials minted for it in that tenant.**
   `RemoveMembership` additionally deletes, in the same statement, every
   `statefs_authenticator` and unused `statefs_enrollment_token` whose
   `identity_id` is this identity and whose `minted_in_tenant_id` is this
   tenant. Grants already cascade. The identity row, its seats elsewhere,
   and credentials minted elsewhere are untouched. This is the same defect
   §14.1 item 2 fixed for tenant deletion, one level down: a credential that
   outlives the seat it was minted for keeps D-A7 family reach into every
   sibling tenant. It applies to the route, not to the caller — an ordinary
   tenant admin removing a member gets the same tightening, which is the
   behaviour a reader of PERMISSIONS §5 already assumes.

### 15.5 D-A9 — CORS on the member data plane, allowlist owned by each application

**Amended 2026-09-13** (after this section first proposed a single
operator-wide `CLUSTER_CORS_ORIGINS` knob). **Decision.** Each registered
application keeps its own origin list and manages it itself. The mechanism below (the list riding the
settings pull, an in-memory check on the member, the preflight answered
before any ticket check, no `Allow-Credentials`) is unchanged; the SOURCE
and the CHECK are not — each application manages its own list through its
own cluster seat, and the member narrows a per-request check to the
application that created the ticket's tenant, not only to the cluster-wide
union.

**Storage: each application's own identity row.** `statefs_identity` gains
`cors_origins TEXT NOT NULL DEFAULT ''` (a comma list, the same convention
`statefs_authenticator.caps` already uses) — meaningful only for kind
`application`, since an application is the one kind a browser needs to
reach on its own account and the one kind already addressed by username at
this door. Bounded at write time (never at read): `https` only, `http`
allowed only for `localhost`/`127.0.0.1`; no wildcards; no comma (the
column is a comma list); at most 8 DISTINCT entries; each a plain
`scheme://host[:port]` origin with no path, query, fragment, or
credentials — a trailing slash is a path and is refused. Case is the one
thing NORMALISED rather than refused: the stored form is the lower-cased
`scheme://host[:port]`, because a browser's own `Origin` header is always
lower-cased and every match downstream is an exact string compare, so a
verbatim `https://App.Example` would be a list entry that could never
match anything with no refusal to say why. The `PUT` echoes back what was
stored, so the caller sees exactly what its members will enforce.

**Management: an application manages its own list, no scope spent.**
`GET`/`PUT /api/v1/cluster/applications/origins[?username=<application>]`
join `clusterSeatRoutes` in spirit — admitted for any LIVE application seat
about ITSELF — but are gated by a dedicated door, `authorizeApplicationSeat`
(cluster credential, or any bearer whose own seat is `_cluster`), rather
than `clusterSeatActor`/`clusterScopeFor`: those two routes carry no
`?tenant=` and act on the CALLER's own identity, not a confined tenant, so
`confinedTenant`'s "resolve `?tenant=`, refuse `_cluster`" shape does not
apply to them at all — see §15.10's own note. No scope is spent minting a
key just to reach this route (the integration's own S1/S2 asks explicitly
declined that cost). A bearer naming any OTHER application's `?username=` is
403; the operator MUST name `?username=` (there is no "self" for the
cluster credential) and may name any application. `PUT` replaces the list
wholesale and bumps the settings epoch.

**Hand-down: the union, plus a per-tenant narrowing.** `cluster.GroupSettings`
carries `cors_origins []string` (the UNION of every LIVE application's own
list plus the operator's own configured `CLUSTER_CORS_ORIGINS`, for the
consoles) and `origins_by_tenant map[string][]string` (a tenant's slug ->
the origins of the application that CREATED it, with the operator's own
list already folded in — an entry exists for EVERY tenant a live
application created, even one whose application has registered nothing,
because absence from this map means "fall back to the union" and the
union carries every OTHER application's origins). Both are computed FRESH on every settings pull and
heartbeat ack (`Server.applicationCORSSettings`) — unlike the group's own
`settings_version`, an application's list can change at any moment, not
only at directory restart, so there is no boot-time value to cache. A
revoked or purged application's rows drop out of both the union and the
per-tenant map on the very next pull (the store's own join is on a LIVE,
non-retired seat).

**The member.** `apiHandler` wraps the mux in a CORS middleware
(`node.CORS`, `node/cors.go`) mirroring the directory's own
(`cluster/pkg/api/server.go`'s `cors`) in shape: a strict allowlist, never
blind `Origin` reflection. On a request carrying an allowed `Origin` it sets
`Access-Control-Allow-Origin: <that origin>`, `Vary: Origin`,
`Access-Control-Allow-Methods: GET, POST, OPTIONS`,
`Access-Control-Allow-Headers: Authorization, Content-Type, X-Statefs-Ticket,
X-Statefs-TS, X-Statefs-Nonce, X-Statefs-MAC, X-Durability`,
`Access-Control-Expose-Headers: X-Statefs-Term, Content-Type` and
`Access-Control-Max-Age: 600`. `Vary: Origin` rides EVERY response the
member answers — allowed, refused, and with no `Origin` header at all —
because the answer depends on that header whichever way it goes, and a
shared cache that did not know it could hand one origin's answer to
another. A literal `*` is matched as the string `*` and never as "any
origin": the member, unlike the directory's console CORS, has no wildcard
opt-in at all, and the operator's own `*` is filtered out of the union
before it is handed down (§15.10) — otherwise a wildcard rig would answer
a preflight 204 and then 403 the very request it had just admitted, since
the tighter check matches exactly. `OPTIONS` answers 204 with those headers and
nothing else — and, unlike the directory's, only when the origin is on the
UNION: an `OPTIONS` from an origin that is not gets 403 with no
`Access-Control-*` header, so a browser's preflight fails as a preflight
rather than appearing to succeed. `DELETE` is not offered, and an empty
union means no header on any response — both unchanged from the original
proposal.

**The tighter check, on the real request, never the preflight.** CORS
headers are advisory (a browser enforces them; a direct caller is
untouched), so the union alone would let application B's registered origin
reach data in a tenant application A created, merely because both origins
happen to sit on the same cluster-wide union. The member closes that: when
a `POST`/`GET /api/v1/state/{ns}` request carries a verified ticket AND an
`Origin` header, the origin must be on the union (as always) AND, when the
ticket's OWN `tenant` claim (`ticket.Payload.Tenant` — the member already
verifies the ticket before touching the namespace at all) names a tenant an
application created, the origin must be in THAT tenant's entry in
`origins_by_tenant` (which already has the operator's own list folded in).
A tenant absent from that map — operator-created, or no application ever
registered an origin — falls back to the union alone. This is a real 403
refusal, not a withheld header: `Verifier.VerifyRequest` (`pkg/ticket`)
exposes the verified `Payload` so the route handler can read `Tenant`
without re-parsing an unverified ticket, and `Node.CORSOriginAllowedForTenant`
(`node/settings.go`) is the one predicate every such route calls.

The first build reached only `POST`/`GET /api/v1/state/{ns}` and disclosed
the index-read routes (`index_routes.go`) as a gap, because their shared
gate `requireReadTicketOverBody` held a bare `*ticket.Verifier` and had no
way to reach the node. The correction pass closed it by making the two
questions inseparable rather than threading a second argument:
`ticketGate` (`node/cmd/statefs-member/ticketgate.go`) carries the
verifier AND the member, `gate.allow` answers both in order — 401 if the
ticket does not verify for this namespace and verb, 403 if it does but the
origin presenting it is not one the ticket's own tenant admits — and BOTH
the state routes and the five index routes now hold a gate rather than a
verifier. There is no ticket-checked route left on the member that can
forget the origin check, which is the point: the gap existed only because
the two questions lived in two places.

**The settings epoch, amended.** The obstacle named in §15.3 — an
origin-list change moves no group's own `settings_version` and so kicks no
pull — is still closed by a settings epoch, but the epoch's SOURCE changed
with the list's ownership: it now bumps on every `PUT` of an application's
own list, and on a revoke or purge of an application that had a non-empty
one, rather than being computed once at boot from a single config value
(`Store.BumpSettingsEpoch` from `putApplicationOrigins`, and
`bumpSettingsEpochIfOriginsSet` INSIDE `RetireMembership`'s and
`PurgeMembership`'s own transactions, so a member never sees a bumped
epoch whose cause has not committed — and so the rule holds for every
caller of the store, not only for the one handler that remembered it). It is read FRESH on every settings pull and
heartbeat ack (`Store.SettingsEpoch`) rather than cached on the `Server` at
boot, for the same reason the union itself is recomputed fresh: the source
of change is no longer "restart with new config" alone. `statefs_cluster_settings`
is kept only as this counter's one row — the origin list itself is NOT
duplicated there; each application's identity row is the one place its own
list lives, so there is exactly one source of truth for it.

A member that has not yet pulled (between boot and its registration kick)
and a member running without a directory both have an empty union and
therefore no CORS, which is the correct answer in both cases: the first is a
window of one registration round-trip, and the second is a dev rig with no
browser in front of it.

### 15.6 D-A10 — a non-admin seat's find answers only what it may open

`GET /api/v1/cluster/namespaces?q=` narrows, for a caller that is neither
the operator nor an admin seat, to the namespaces that caller could obtain a
ticket for. The rule is `handleTicket`'s own (`identity.go:2650`-`:2686`),
re-read as a set:

- the pin's `owner_membership_id` is this seat, **or**
- the pin has no owner (`owner_membership_id IS NULL`) — an unowned pin is
  reachable by any seat in the tenant, exactly as at ticket time, **or**
- a `statefs_grant` row exists for `(this seat, namespace)`, **or**
- the pin's owner is a seat this caller sponsors
  (`statefs_membership.sponsor_id` = this seat).

The operator (`X-Cluster-Token`) and any seat with `IsAdmin` keep the whole
tenant wall unchanged — `IsAdmin` alone, not `IsAdmin && manage`, because
that is the predicate the ticket route uses and parity with tickets is the
whole point. `?owner=` and `?q=` stay filters **inside** whichever wall
applies: they narrow the set, never widen it, and an admin's `?owner=<other
seat>` still works as the console's inspector expects.

**Query shape and paging.** One statement, not two: `FindByName` takes a new
`viewer` argument (the caller's membership id; empty means "no narrowing",
which is what the operator and an admin pass) and appends the visibility
predicate to its existing `WHERE`, as a left join to `statefs_grant` on
`(membership_id = viewer, namespace)` and a left join to
`statefs_membership` on the owner row for the sponsor test. The predicate is
therefore inside the same `WHERE` as `q` and `owner`, so `LIMIT`/`OFFSET`
apply to the filtered set — **filter before paging**. Paging a tenant-wide
set and filtering the page afterwards is the alternative and is rejected
below: it returns short pages, makes `count` meaningless, and leaks the
tenant's size through the offset at which results stop.

### 15.7 Options considered

| | S1 — how the door matches | S2 — where the origin list lives | S3 — where the filter runs |
|---|---|---|---|
| **chosen** | `r.Pattern` keys the closed table | directory, on the settings pull, with a settings epoch | one SQL predicate in `FindByName`, filtered before paging |
| rejected A | path prefix or regex normalisation of `r.URL.Path` | `MEMBER_CORS_ORIGINS` on each member | a second store method `NamespacesVisibleTo(membershipID)`, intersected in Go |
| rejected B | a scope argument passed at mount time per route | a wildcard `*` on the member | filter the page after reading it |
| rejected C | drop the table, use a method-and-prefix rule | the portal proxies member reads through the directory | give the seat a per-namespace ticket probe and filter on the answer |

**S1 rejected A — normalise the path.** Rewrite `/api/v1/tenant/members/agent-7`
to `/api/v1/tenant/members/{name}` before the lookup. Rejected: it
reimplements the router's own matching in a second place, and the day the
two disagree the disagreement is a hole in the closed table, which is the
one structure in this RFC that must not have holes. `r.Pattern` *is* the
router's answer.

**S1 rejected B — a scope per route at mount time.** `mux.HandleFunc` wraps
each handler with the scope it needs. Rejected: the table stops being one
readable list of what an application may reach — the property
`TestApplicationRouteCeilingIsClosed` asserts and a reviewer checks in one
screen — and a route mounted without the wrapper is open by omission rather
than closed by omission.

**S1 rejected C — a method-and-prefix rule.** "A cluster seat may call
anything under `/api/v1/tenant/` except a deny list." Rejected outright: it
inverts the default, and §6 chose a closed table precisely so that every
route added to the tenant plane later is shut to applications until somebody
opens it deliberately.

**S2 rejected A — `MEMBER_CORS_ORIGINS`.** Simple, no new field on a shared
type, no epoch, and works with the directory down or absent. Rejected as the
primary: it is per-member configuration for an installation-wide fact, so
adding an origin is a rolling restart of every member, and a member whose
environment drifts from its siblings answers CORS differently depending on
which one the browser reached — a class of bug that is invisible until a
user hits the wrong pod. Worth re-opening only as a seed for the pre-pull
window (Q10).

**S2 rejected B — reflect any origin (`*`).** Rejected: the member is on the
data path and a browser reaching it carries a ticket and possibly an
`Authorization` header; the directory already refuses blind reflection
(`server.go:301`) and the member has strictly more to lose.

**S2 rejected C — proxy member reads through the directory.** No member
change at all. Rejected: it puts the directory on the data path, which every
RFC from RFC-0002 onward has kept it off, and it would have to forward
ticket headers it has no business seeing.

**S3 rejected A — `NamespacesVisibleTo(membershipID)` as its own method.**
The shape first proposed. Rejected as a separate call: the visible set
and the `q`/`owner` filters have to compose *before* `LIMIT`, so either this
method takes `q`, `owner`, `limit` and `offset` too — at which point it is
`FindByName` with a longer name — or the intersection happens in Go over an
unbounded read of the tenant, which is the thing PageCap exists to prevent.
Kept as the rejected alternative, not as a second port.

**S3 rejected B — filter the returned page.** Read a page under the tenant
wall, drop what the caller may not open, answer what is left. Rejected:
short pages, a `count` that means nothing, and the offset at which results
run out still discloses how many namespaces the tenant holds.

**S3 rejected C — probe the ticket route per candidate.** Perfect parity by
construction. Rejected: one directory round trip per row, and the ticket
route mints a ticket as a side effect.

### 15.8 Invariants (continuing §7)

- **I-7** The route table stays closed and is matched by **pattern**: a
  cluster seat reaches exactly the routes named in `clusterSeatRoutes`, and a
  request whose registered pattern is absent from it — including one that
  reached a handler without being routed — is 403.
- **I-8** Opening a route never widens whom a confined cluster seat may
  name. Every username on every one of the seven new rows passes D-A6
  through `memberOf`/`selfOrAdmin`, and no route carries its own copy of
  that rule.
- **I-9** Removing a seat removes everything that seat could have used in
  that tenant: its grants there (cascade) and every credential minted there
  for that identity. The identity row, its seats elsewhere, and credentials
  minted elsewhere survive.
- **I-10** The member's CORS list is an allowlist and grants nothing: an
  origin not on it receives no `Access-Control-*` header and its preflight is
  refused, the member matches EXACTLY and so never reflects an arbitrary
  `Origin` (it has no wildcard opt-in, unlike the directory's console
  CORS), `Vary: Origin` rides every response so no cache can cross the
  two answers, and no `Access-Control` header changes what the ticket
  verifier accepts.
- **I-11** A find answers a subset of what the caller could obtain a ticket
  for. `?q=` and `?owner=` narrow that subset; neither widens it; and the
  page limit applies to the narrowed set, so no count or offset discloses
  the size of the set the caller cannot see.

### 15.9 Shape — C0 to C4

**C0 — in one picture.** Plain words: an application manages its own agents'
seats and keys inside the tenants it made, a browser talks to a member
directly because the member was told which website to trust, and a seat
searching a tenant sees only the namespaces it could actually open.

```mermaid
flowchart TB
  app["an application<br/>manages its own agents"] --> tenants["the tenants it created:<br/>seats, keys, grants"]
  browser["a browser at app.example.com"] --> member["a member<br/>that was told this origin is allowed"]
  seat["a seat searching"] --> visible["only the namespaces it owns<br/>or holds a grant on"]
```

Omits: the operator, who is narrowed by none of this.

**C1 — contexts.** Omits: the query service and the replication feed, which
none of the three touches.

```mermaid
flowchart TB
  application["application<br/>operator token, scopes"] -->|"S1 seats, keys, grants in its own tenants"| directory["directory"]
  portal["browser at app.example.com"] -->|"S2 preflight, then GET and POST with a ticket"| member["member (data plane)"]
  portal -->|"S3 find, and the ticket mint"| directory
  operator["operator (X-Cluster-Token)"] -->|"unchanged everywhere"| directory
  directory -->|"settings pull: namespaces plus the CORS origin list"| member
  directory --- postgres[("Postgres<br/>identity, authenticator, membership,<br/>grant, namespace pin")]
```

**C2 — containers.** Omits: the operator console, which reaches none of the
three new surfaces.

```mermaid
flowchart TB
  subgraph directorybox["directory (cluster/)"]
    door["clusterScopeFor + clusterSeatActor<br/>pattern-keyed closed table [changed]"]
    routes["handleMember, handleAuthenticators,<br/>handleAuthenticatorDelete, handleGrants<br/>tenantAdminPower [changed]"]
    find["findByName<br/>viewer narrowing [changed]"]
    settings["handleGroupSettings<br/>cors_origins plus settings epoch [changed]"]
    store["postgres store<br/>FindByName viewer, RemoveMembership sweep [changed]"]
    door --> routes
    routes --> store
    find --> store
    settings --> store
  end
  subgraph memberbox["member (node/)"]
    cors["cors middleware [new]"]
    mux["data plane mux<br/>unchanged"]
    apply["applySettings<br/>stores the origin list [changed]"]
    cors --> mux
  end
  settings --> apply
  apply --> cors
```

**C3 — components.** The three mechanisms, side by side.

```mermaid
flowchart TB
  subgraph s1["S1 the door and the confinement chain"]
    req["request on /api/v1/tenant/*"] --> pat["clusterScopeFor<br/>r.Pattern in clusterSeatRoutes"]
    pat -->|"absent"| no403["403 an application may not call this route"]
    pat -->|"present"| cap["id.Can(scope)"]
    cap --> conf["confinedTenant<br/>?tenant= is a tenant this seat created"]
    conf --> pow["tenantAdminPower<br/>a confined cluster seat is this tenant's admin"]
    pow --> nam["memberOf / selfOrAdmin<br/>applicationMayNameIdentity (D-A6)"]
    nam --> handler["the handler, unchanged"]
  end
  subgraph s2["S2 the member CORS middleware"]
    hit["request with an Origin header"] --> allow{"origin on the pulled list?"}
    allow -->|"no"| bare["no Access-Control header<br/>OPTIONS answers 403"]
    allow -->|"yes"| hdrs["allow-origin, vary, methods,<br/>headers, expose, max-age"]
    hdrs --> pre{"method is OPTIONS?"}
    pre -->|"yes"| p204["204, no body"]
    pre -->|"no"| ticket["the ticket verifier, unchanged"]
  end
  subgraph s3["S3 the find query"]
    q["GET /api/v1/cluster/namespaces?q="] --> who{"operator or IsAdmin?"}
    who -->|"yes"| wall["FindByName with viewer empty<br/>the whole tenant wall"]
    who -->|"no"| vis["FindByName with viewer = this seat<br/>owner or unowned or grant or sponsor"]
    wall --> page["q and owner filter, then LIMIT and OFFSET"]
    vis --> page
  end
```

**C4 — code.** One sequence per ask.

```mermaid
sequenceDiagram
  participant A as application
  participant D as directory mux
  participant H as handleAuthenticators
  participant S as store
  A->>D: POST /api/v1/tenant/authenticators?tenant=acme with Bearer
  D->>H: routed, r.Pattern = POST /api/v1/tenant/authenticators
  H->>H: clusterScopeFor finds enroll.mint, id.Can(enroll.mint)
  H->>S: TenantBySlug(acme), created_by_membership_id equals this seat
  H->>S: IdentityByUsername(agent-7)
  H->>H: applicationMayNameIdentity, created by this application and seated only here
  H->>H: normalizeCaps to read and write and own, scope names refused
  H->>S: AddAuthenticator(public_key, minted_in_tenant_id = acme)
  S-->>H: unique violation on (kind, material) maps to ErrConflict
  H-->>A: 409 already registered, or 200 with the authenticator record
```

```mermaid
sequenceDiagram
  participant B as browser at app.example.com
  participant C as member cors middleware
  participant M as member mux
  participant V as ticket verifier
  B->>C: OPTIONS /api/v1/state/orders with Origin and Access-Control-Request-Headers
  C->>C: origin is on the list the settings pull delivered
  C-->>B: 204 with allow-origin and allow-methods and allow-headers and max-age
  B->>C: POST /api/v1/state/orders with X-Statefs-Ticket and MAC and X-Durability
  C->>M: headers set, request passed through untouched
  M->>V: Authorize the ticket against the body MAC
  V-->>M: accepted or refused, unchanged by CORS
  M-->>B: the answer, carrying allow-origin and vary
```

```mermaid
sequenceDiagram
  participant U as a non-admin seat
  participant F as findByName
  participant S as store
  U->>F: GET /api/v1/cluster/namespaces?q=ord&limit=50
  F->>F: tenantActorCap resolves the seat, IsAdmin is false
  F->>S: FindByName(tenant, q=ord, owner=, viewer=this membership, 50, 0)
  S->>S: WHERE tenant matches AND (owner is me OR owner is null OR a grant exists OR I sponsor the owner)
  S->>S: then the q filter, then ORDER BY pinned_at DESC, then LIMIT and OFFSET
  S-->>F: only the rows this seat could mint a ticket for
  F-->>U: 200 with count over the narrowed set
```

C5 is not reached: below C4 the change is the handlers and the one store
statement named in §15.10.

### 15.10 Ports and contracts (normative)

- `clusterScopeFor` MUST look the request up by `r.Pattern`, and
  `clusterSeatRoutes` MUST be keyed by registered mux patterns. A request
  whose `r.Pattern` is empty or absent from the table MUST be refused 403.
- `clusterSeatRoutes` MUST gain exactly the seven rows of §15.4 and no
  others. `PATCH /api/v1/tenant/members/{name}`,
  `POST /api/v1/tenant/members/{name}/password`, `GET /api/v1/tenant/graph`,
  `GET /api/v1/tenant/sessions`, and every `/api/v1/cluster/namespaces*`
  route MUST stay absent.
- `tenantAdminPower(a actor) bool` MUST be the single predicate
  `a.operator || (a.IsAdmin && a.Can(auth.CapManage)) || a.clusterSeated()`,
  and `selfOrAdmin` and `handleGrants` MUST both use it. No other call site
  may re-derive it.
- Every route in the table that names a username MUST resolve it through
  `memberOf` or `selfOrAdmin`, so `applicationMayNameIdentity` runs. No new
  call to `applicationMayNameIdentity` may be added at a handler.
- `Store.RemoveMembership(ctx, tenantID, username)` MUST, in one
  transaction, delete the membership row and every `statefs_authenticator`
  and unused `statefs_enrollment_token` whose `identity_id` is that identity
  and whose `minted_in_tenant_id` is `tenantID`. It MUST NOT touch the
  identity row, its other seats, or credentials minted elsewhere.
- **(D-A9, amended 2026-09-13)** `statefs_identity` MUST gain
  `cors_origins TEXT NOT NULL DEFAULT ''`, meaningful only for kind
  `application`. `Store.SetApplicationCORSOrigins`/`ApplicationCORSOriginsOf`
  MUST be its one writer and reader; the API layer MUST validate before
  either is called and MUST store the NORMALISED result: at most 8
  distinct origins, each a plain `scheme://host[:port]` with no
  path/query/fragment/credentials and no comma, `https` unless the host
  is `localhost` or `127.0.0.1`, never a wildcard. Scheme and host are
  lower-cased (the only normalisation; every other malformed entry is a
  400), duplicates are collapsed after normalising, and the `PUT` answers
  the stored list.
- `GET`/`PUT /api/v1/cluster/applications/origins[?username=<application>]`
  MUST be gated by a door admitting the cluster credential OR any bearer
  whose own seat is `_cluster` (`authorizeApplicationSeat`) — NOT
  `clusterScopeFor`/`clusterSeatActor`, since these two routes carry no
  `?tenant=` and act on the caller's own identity. A bearer naming any
  OTHER application's `?username=` MUST be refused 403; the operator MUST
  be refused 400 for omitting `?username=`. A successful `PUT` MUST call
  `Store.BumpSettingsEpoch`.
- `cluster.GroupSettings` MUST gain `CORSOrigins []string` (JSON
  `cors_origins`: the UNION of every live application's own list plus the
  operator's own configured list) and `OriginsByTenant map[string][]string`
  (JSON `origins_by_tenant`: a tenant's slug -> the origins of the
  application that created it, with the operator's own list already folded
  in). `Store.ApplicationOrigins` MUST answer both, joined on a LIVE
  (non-retired) application seat, so a revoked or purged application drops
  out of both on the next read with no separate cleanup step. It MUST
  carry an entry for EVERY tenant a live application created, INCLUDING
  one whose application has registered no origin (an empty entry): absence
  from the map means "fall back to the union", so omitting such a tenant
  would open it to every other application's origins. The operator's own
  configured `*`, if any, MUST be filtered out before either is handed
  down — the member has no wildcard opt-in (I-10).
- The version reported by `GET /api/v1/cluster/groups/{id}/settings` and by
  the heartbeat ack MUST be the group's own settings version plus a
  cluster-wide, monotonically non-decreasing settings epoch
  (`Store.SettingsEpoch`), read FRESH on every call — never cached at
  boot, since an application may change its own list at any time. Both
  routes MUST report the same value (`Server.currentSettingsEpoch` is
  their one shared read). The epoch MUST be advanced on every successful
  origin-list `PUT` (`Store.BumpSettingsEpoch`) and on a revoke or purge
  of an application whose list was non-empty — the latter INSIDE
  `RetireMembership`'s and `PurgeMembership`'s own transactions
  (`bumpSettingsEpochIfOriginsSet`), so a member never sees a bumped epoch
  whose cause has not committed, and so the rule belongs to the store
  rather than to whichever handler remembered it.
- `node.Node` MUST gain `SetCORSOrigins(union []string, byTenant map[string][]string)`
  and `CORSOrigins() []string`, following the shape of `SetCordon`/`Cordoned`
  but carrying both values together under one lock; `applySettings` MUST be
  their one writer from the pull, exactly as it is for cordon and
  durability. `node.Node` MUST also gain
  `CORSOriginAllowedForTenant(tenantSlug, origin string) bool`: true when
  `origin` is empty (no browser call) or the union is empty (CORS off);
  otherwise false unless `origin` is on the union AND, when `tenantSlug` has
  an entry in the per-tenant map, `origin` is in THAT entry too.
- `apiHandler` MUST wrap the mux in a CORS middleware (`node.CORS`) that
  sets `Access-Control-*` headers only for an origin on the current UNION,
  MUST match an origin EXACTLY (no wildcard entry, no reflection of an
  arbitrary origin), MUST answer `OPTIONS` 204 for an allowed origin and
  403 for any other, MUST set `Vary: Origin` on EVERY response it passes
  or answers — allowed, refused, and with no `Origin` header at all — and
  MUST NOT alter what the ticket verifier accepts. An empty union MUST
  produce no `Access-Control` header on any response.
- `pkg/ticket.Verifier` MUST gain `VerifyRequest(...) (Payload, error)`
  answering the verified ticket alongside `Authorize`'s existing error, so
  a caller can read `Payload.Tenant` only once the signature is checked.
  EVERY ticket-gated route on the member MUST reach it through ONE shared
  gate, `ticketGate.allow` (`node/cmd/statefs-member/ticketgate.go`),
  which verifies the ticket (401) and then refuses 403 when
  `Node.CORSOriginAllowedForTenant` answers false for the request's
  `Origin` header and the verified ticket's tenant. A route MUST hold a
  gate, never a bare `*ticket.Verifier`: that is what makes it impossible
  to add a ticket-gated route that checks the ticket and forgets the
  origin. This covers `POST`/`GET /api/v1/state/{ns}` and all five
  index-read routes (`index_routes.go`, through
  `requireReadTicketOverBody`).
- `Store.Migrate` MUST be a no-op that takes no lock when the database
  already carries this exact schema, matched on the SHA-256 of `schema.sql`
  stamped in `statefs_schema_state`. `ALTER TABLE … IF NOT EXISTS` takes
  ACCESS EXCLUSIVE before it discovers there is nothing to do, so a
  "harmlessly idempotent" re-run still queues behind — and deadlocks
  with — ordinary multi-table transactions; `schema.sql`'s advisory lock
  serialises migrators against each other and cannot help there.

- `Store.FindByName` MUST take a `viewer string` argument. Empty means no
  narrowing. Non-empty MUST restrict the result to pins whose
  `owner_membership_id` is `viewer`, or is NULL, or for which a
  `statefs_grant` row exists for `(viewer, namespace)`, or whose owner's
  membership has `sponsor_id = viewer`. The narrowing MUST be part of the
  same `WHERE` as `q` and `owner`, so `LIMIT` and `OFFSET` apply to the
  narrowed set.
- `findByName` MUST pass `viewer = a.MembershipID` unless `a.operator` or
  `a.IsAdmin`, in which case it MUST pass the empty string.

### 15.11 Test plan

**Unit, at the HTTP level against the fake store, driving the real mux**
(the pattern-keyed door makes routing part of the contract):

- `TestClusterSeatRouteTableIsKeyedByPattern` — a `DELETE` on
  `/api/v1/tenant/members/agent-7` resolves the row registered as
  `DELETE /api/v1/tenant/members/{name}`; a handler invoked without the mux
  is refused.
- `TestApplicationRouteCeilingIsClosed` (existing, extended) — the seven new
  patterns pass; `PATCH …/members/{name}`, the password route, the graph,
  the sessions list, and every namespace route remain 403.
- `TestApplicationRemovesItsOwnAgent` — 200 `{"removed"}`; the identity row
  survives; grants in that tenant are gone; credentials minted in that
  tenant for that identity are gone; a credential the same identity holds
  from another tenant survives.
- `TestApplicationRefusedRemovingAPersonItMerelySeated` — 403, decided
  before the kind is read.
- `TestApplicationRefusedRemovingAnUnseatedIdentity` — 404 for an identity
  that exists and is its own but holds no seat here; 404 `unknown identity`
  for one that does not exist.
- `TestApplicationListsAndRevokesItsAgentKey` — the GET answers the existing
  shape; the DELETE by `{id}` answers 200; both refuse a foreign identity.
- `TestApplicationRegistersAgentKey` — 200, `minted_in_tenant_id` is this
  tenant, caps narrowed to the tenant vocabulary, a scope name in `caps` is
  400, the same public key twice is 409.
- `TestApplicationGrantsAndRevokesAccess` — POST and DELETE succeed for a
  namespace owned by this tenant; a namespace in another tenant is 404; a
  grantee failing D-A6 is 403; `access` other than read or write is 400.
- `TestApplicationGrantListIsTheTenantsGrants` — the GET answers the
  tenant's grants, not `grantsOnMine`.
- `TestTenantAdminPowerIsOnePredicate` — an ordinary non-admin seat is
  refused on all seven; an admin seat is unchanged; a `manage`-holding
  cluster seat is unconfined as §14 says.
- `TestEachApplicationRouteDemandsItsOwnScope` — the per-row half the
  matrix could not show, since `TestApplicationRouteCeilingIsClosed` holds
  every scope at once: each of the seven passes the door ONLY with the
  scope `clusterSeatRoutes` names for it and is 403 with either of the
  other two.
- `TestMemberCORSPreflight` — an allowed origin gets 204 with every header
  of §15.5; a foreign origin gets 403 and no `Access-Control` header; an
  empty list produces no header at all; a `POST` with an allowed origin
  still requires a valid ticket.
- `TestMemberCORSAlwaysVariesOnOrigin` — `Vary: Origin` on every response
  in every rig (allowed, refused, no `Origin`, no allowlist pulled), so no
  shared cache can hand one origin's answer to another.
- `TestMemberCORSNeverReflectsBlindly` — the match is exact: a literal
  `*` in the list is the string `*`, never "any origin", at the predicate
  and through the middleware.
- `TestIndexRoutesApplyTheTighterOriginCheck`
  (`node/cmd/statefs-member`) — the index read surface shares the state
  routes' gate, so a ticket for application A's tenant is 403 when
  application B's union-listed origin presents it, and a request with no
  `Origin` header is unaffected. This is the oracle for the gap §15.5's
  first build disclosed.
- `TestMemberCORSOriginsComeFromTheSettingsPull` — a pull carrying
  `cors_origins` changes the answer within one apply; a pull without the
  field leaves it unchanged.
- **(D-A9, amended)** `TestApplicationManagesItsOwnOrigins` — GET answers
  empty before anything is set; PUT replaces the list wholesale and bumps
  the settings epoch; a bearer naming another application's `?username=` is
  403; the operator must name `?username=` (400 otherwise) and may name any
  application.
- **(amended)** `TestApplicationOriginsAreNormalised` — a mixed-case entry
  is stored (and answered) lower-cased, duplicates collapse, and the GET
  reads back exactly what the PUT answered.
- **(amended)** `TestApplicationOriginsValidation` — at most 8 entries;
  `https` accepted, `http` accepted only for `localhost`/`127.0.0.1`; a
  wildcard, a path, a trailing slash, a query, a comma, credentials, or a
  bad scheme are each 400.
- **(amended)** `TestCORSOriginAllowedForTenantAppliesTheTighterCheck`
  (`node` package) — an origin absent from the union is refused for every
  tenant; application A's origin passes for a tenant A created and is
  refused for one B created (even though both sit on the union); the
  operator's own origin passes for every tenant, including one no
  application created (falls back to the union).
- `TestSettingsEpochMovesTheVersion` — **(amended)** `BumpSettingsEpoch`
  advances by exactly one on every call and `SettingsEpoch` reads it back
  unchanged; the settings route and the heartbeat ack report the same
  freshly-read value (`Server.currentSettingsEpoch`).
- `TestFindNarrowsToVisible` — a non-admin seat sees its own, an unowned
  pin, a granted one, and one owned by a seat it sponsors, and not the rest;
  an admin and the operator see the tenant.
- `TestFindFiltersBeforePaging` — with `limit=2` over a tenant of ten of
  which three are visible, the first page is two visible rows and the second
  is one, never a short page padded from the invisible set.
- `TestFindOwnerFilterStaysInsideTheWall` — `?owner=<another seat>` for a
  non-admin answers only the intersection, never that seat's namespaces.
- `permissions_matrix_test.go` — rows for an application with each scope set
  against each of the seven routes, and a revoked one.

**Store tests** (`cluster/pkg/postgres`): `TestRemoveMembershipSweepsCredentialsMintedThere`
and `TestFindByNameViewerNarrowing` (owner, unowned, grant, sponsor, and the
paging boundary) against the real schema, which the api-package fake only
mirrors. **(D-A9, amended)** also `TestApplicationCORSOriginsRoundTripAndValidateKind`
(round-trips, and refuses a non-application target), `TestApplicationOriginsUnionAndByTenant`
(the union and per-tenant map, and a revoked application dropping out of
both), `TestApplicationOriginsNarrowsATenantOfAnApplicationWithNoOrigins`
(an application that registered nothing still gets its tenants an entry,
so the union does not become their fallback),
`TestBumpSettingsEpochAlwaysAdvances`, and `TestRevokeBumpsTheSettingsEpoch`
(revoke and purge of an application WITH origins each advance the epoch;
one without origins moves nothing).

Also `TestMigrateTakesNoLocksWhenTheSchemaIsCurrent` and
`TestMigrateIsSafeAgainstAConcurrentMigrator`
(`cluster/pkg/postgres/migrate_concurrent_test.go`): the first holds ROW
EXCLUSIVE on a table the script `ALTER`s and requires `Migrate` to return
at once, which is what stops a no-op migration deadlocking with live
traffic (the intermittent `pq: deadlock detected` this branch's build
saw); the second races eight migrators.

**Identity smoke** (the applications chapter; the script is not in this repository)
— five new oracles for D-A8/D-A10, plus one for the amended D-A9:

1. an application seats an agent, then removes it, and the removal answers
   200 while the identity survives;
2. it lists its agent's keys, registers one from a keypair it generated, and
   revokes it;
3. it grants its agent a namespace it owns in that tenant and revokes the
   grant;
4. it is refused, 403, on a person an operator created that it merely
   seated — on remove, on the key list, and on the grant;
5. a non-admin seat's `?q=` on a tenant holding several namespaces answers
   only the one it was granted;
6. **(amended)** an application sets and reads back its own CORS origin
   list through `/api/v1/cluster/applications/origins`, and a preflight
   against a live member's route with that origin answers 204 with the
   origin echoed back — guarded to skip with a note when the rig's own
   member has not (yet) pulled any origins.

**Member drill:** a browser-style `OPTIONS` against a member on the kind rig
with `Origin: https://app.example.com` answers 204 with the ticket headers
allowed (and `Vary: Origin`, and no `Allow-Credentials`), and the same
`OPTIONS` from `https://evil.example` answers 403 with no `Access-Control`
header. The smoke POLLS the first for up to 60s rather than asking once:
the origin reaches the member through the settings pull the epoch bump
kicks, so a single immediate question would race the heartbeat and
"skip" on a rig where the mechanism works perfectly. Only a member whose
union is still empty after that window (an `OPTIONS` that falls through
to the mux, 405) is an honest skip. **(amended)** A request carrying a ticket for a
tenant application A created, presented with application B's own (union-listed)
origin, answers 403 from the tighter check — pinned directly at the unit
level (`TestCORSOriginAllowedForTenantAppliesTheTighterCheck`) rather than
through a second live-rig drill.

### 15.12 Open questions (continuing §12's numbering)

- **Q8.** `POST /api/v1/tenant/authenticators` accepts `api_key` as well as
  `public_key` today; the published contract names only
  `public_key`. Should a confined cluster seat be refused `api_key`?
  **Recommendation:** no — accept both. Refusing it is new refusal code for
  no gain: the application may already mint an `en_` enrollment token, which
  yields a credential by the same round trip, and an agent that cannot hold
  a private key has nothing else to present.
- **Q9.** With `caps` omitted, `normalizeCaps` defaults to
  `read,write,own`, so an application's one-line POST mints its agent a
  full-power credential. Should the default stay, or should a confined
  cluster seat be required to name `caps` explicitly?
  **Recommendation:** keep the default. It is what every other minting
  caller gets, the credential is fenced to this tenant family by D-A7
  anyway, and a special default here would be a rule a reader of
  PERMISSIONS §5 has no way to predict.
- **Q10.** The pre-pull window and the directory-less rig have no CORS at
  all under D-A9. Should `MEMBER_CORS_ORIGINS` survive as a static seed that
  a later pull overrides?
  **Recommendation:** no, not in v0.5.22. The window is one registration
  round trip, a rig with no directory has no portal in front of it, and one
  source for the list is the property that makes D-A9 worth the epoch. Add
  the seed only if a real deployment shows the window mattering.
- **Q10a (answered in the build).** The operator's `CLUSTER_CORS_ORIGINS`
  may carry `*` for the consoles. It is filtered out of what members are
  handed and the member honours no wildcard of its own: a data-plane
  member reflecting any origin is what I-10 exists to forbid, and a
  wildcard that reached one would also contradict the tighter check,
  which matches exactly — the preflight would say 204 and the request
  that followed would be 403. A dev rig that wants a browser at a member
  registers that origin on an application, exactly as a real deployment does.
- **Q11.** `Access-Control-Allow-Credentials` is not proposed, so a browser
  may not send cookies to a member. Is that right?
  **Recommendation:** yes — the member authenticates by ticket, never by
  cookie, and allowing credentials would make an allowlist slip far more
  expensive.
- **Q12.** D-A10's parity with tickets includes **unowned** pins, which any
  seat in the tenant may open. That means a non-admin seat still sees every
  namespace nobody has claimed. Is parity the right line, or should find be
  stricter than tickets here?
  **Recommendation:** parity. Find that hides what a ticket would grant is a
  worse surprise than find that shows it, and the answer to unowned pins is
  to stamp owners (§14.1 item 10 already made create do so), not to make two
  routes disagree.
- **Q13.** §15.4's `RemoveMembership` sweep applies to the route, so an
  ordinary tenant admin removing a member also loses that member's
  tenant-minted credentials. Confirm that is wanted, rather than scoping the
  sweep to cluster-seat callers.
  **Recommendation:** apply it to the route. One rule per route is the
  house form, a credential that outlives its seat is the same defect §14.1
  item 2 fixed one level up, and a caller-dependent sweep is a rule nobody
  can read off the route.
- **Q14.** Should the console's applications tab surface the three new
  capabilities (an application's agents, their keys, their grants), or does
  v0.5.22 stop at the API the portal calls?
  **Recommendation:** stop at the API. The portal is the consumer; the
  operator console already reaches all three through the operator path, and
  the tab would be read-only duplication.

**Status:** ✅ Built 2026-09-13; released in v0.5.22.

---

## 16. Amendment — application-created namespaces (2026-09-14)

- **Decision:** Proposed 2026-09-14: an application
  may create namespaces and manage the ones it creates. The route and
  field contract was published and approved in review; this section records it.
- **Decisions:** D-A11 (application-created namespaces).
- **Build:** ✅ built on `cluster/app-namespaces`, merged 2026-09-15;
  released in v0.5.25.

### 16.1 The problem

Until now an application could seat identities, mint their keys, and grant
them namespaces — but it could not MAKE a namespace. Every namespace an
application's users needed had to be created by the operator with
`?tenant=<slug>` on `/api/v1/cluster/namespaces` (see the existing
identity drill, which does exactly that before the application can grant
it). For an application, that means an operator must act for every
namespace its users need.

The namespace routes were deliberately outside an application's ceiling:
§6.3 reads "every namespace route (those need write or manage, which a
cluster seat's scopes are not)". That reasoning holds for the OPERATOR
plane, whose routes are about the data — cordon, durability, index
declaration, the meta read a data bearer performs. It does not hold for
lifecycle, which is the same kind of act as seating a member.

### 16.2 D-A11 — an application creates and manages what it created

Four routes on the tenant plane, each confined twice: by D-A3 (the
`?tenant=` must be a tenant this application created) and by a new
`created_by_membership_id` column on the pin row.

| route | scope | confined to |
| --- | --- | --- |
| `POST /api/v1/tenant/namespaces?tenant=<slug>` | `member.create` | tenants this application created |
| `PATCH /api/v1/tenant/namespaces/{ns}?tenant=<slug>` | `member.create` | namespaces it created |
| `DELETE /api/v1/tenant/namespaces/{ns}?tenant=<slug>` | `member.create` | namespaces it created |
| `GET /api/v1/tenant/namespaces?tenant=<slug>[&q=][&order=last_append]` | `tenant.read` | namespaces it created |

No new scope. Creating and managing a namespace is the same kind of act as
seating a member, and D-A2's four scopes already name it; a fifth scope
would also mean re-enrolling every application key that exists.

**`created_by_membership_id` is the whole confinement key.** It is stamped
once, at creation, with the application's `_cluster` membership, and never
changed afterwards — not by PATCH, not by a later create of the same name,
not by a grant. A namespace created by an operator or by a person keeps it
NULL, and no application can manage a NULL-creator namespace even inside
its own tenant. This mirrors what tenants already record about the
application that created them (§14, D-A6).

**`owner_membership_id` stays NULL** on an application-created namespace.
The application is not a seated member of the tenant and must not become
the namespace's owner: ownership is what gives a SEAT its data rights, and
the application has none. A namespace with a NULL owner is the existing
"admin-managed" shape, which is precisely why the grant routes already
accept it (§16.4).

**A creator makes the ticket path grant-gated**, and this amendment
changes `handleTicket` to say so. Until now an ownerless pin was
TENANT-WIDE: `/auth/ticket` only consulted grants when a namespace had an
owner who was somebody else, so any seat in the tenant holding `read` or
`write` could open an unowned namespace. That is right for an
operator-created pin (nobody claimed it, the tenant shares it) and wrong
for an application-created one: every namespace the application makes is
ownerless BY DESIGN, so without a change the grants it hands out would
decide nothing and one customer's team conversation would be open to
every identity that application ever seated in the tenant. So the rule
becomes: a namespace with a creator is grant-gated for non-admin seats,
exactly as an owned one is. Tenant admins keep their tenant-wide reach,
and an operator-created ownerless pin keeps the old behaviour — the
change gates CREATORS, not every ownerless pin. It costs one extra read
on the ticket path, and only where the owner is NULL.

**No read and no write.** The application holds no ticket and takes no
grant on what it creates. Its users do the data work; the application does
the lifecycle. This is the design line, and it is why an
application-created namespace is useful to the application without making the
application a universal reader of its customers' data.

**The operator is refused on these four routes**, though it is refused
nowhere else on the tenant plane. It has the full namespace plane at
`/api/v1/cluster/namespaces`, and admitting it here would create
namespaces with a NULL creator that no application could then manage —
a silent trap rather than a capability.

**`durability` and `indexes` stay operator-only** and are refused with 400
rather than silently dropped, so a portal that asks for one learns that it
did not get it. If the portal needs a durability floor at creation, the
field moves into the create body rather than being inferred.

### 16.2a The tenant record itself: rename (2026-09-15)

The same reasoning reaches one field the application already owns in
everything but name. An application provisions a tenant; when the
organisation behind it is renamed, the application is the only thing that
knows. So `PATCH /api/v1/cluster/tenants/{slug}` `{display_name}` — the
operator on any tenant, an application on a tenant it created (D-A3),
under the existing `tenant.create`, `_cluster` refused to everyone
including the operator, since the reserved seat's name is structural.

The **slug never changes**. It is the tenant's identity in every URL,
every token claim and every namespace's scope; moving it is a migration,
not a rename, and the two should not share a route. Nothing else on the
record is touched, renaming to the value already stored is a 200, and
display names are deliberately NOT unique — two organisations may share
one, and a tenant's identity is its slug — so there is no conflict to
report. An empty name is refused (400) although creation permits one: a
rename to nothing is almost always a caller's bug, and afterwards the two
are indistinguishable.

### 16.3 Idempotent create, exactly as the operator plane has it

A POST naming a name that already exists never takes it over (§14.1 item
12's rule, on this plane):

- created by THIS application → 200, the record unchanged. Clients create
  idempotently; a create that answers "it is already yours, here it is"
  breaks none of them and overwrites nothing.
- anything else, NULL creator included → 403, worded so it adds nothing to
  what the caller could learn by asking for the namespace directly.

### 16.4 Grants: already true, now proven

The contract asked for the S1 grant rows to start accepting a
namespace with no seated owner when its creator is the calling
application. They already do, and the reason is worth recording rather
than re-implementing: `tenantAdminPower` (§15.4, D-A8) already counts a
confined cluster seat as the tenant's admin, and the grant POST then only
requires the namespace's `tenant_id` to equal the acting tenant. An
application-created namespace is stamped with exactly that tenant, so
granting and revoking on it works with no new code. What this amendment
adds there is TESTS, not behaviour.

One thing worth saying plainly, because it is easy to assume otherwise: an
application CAN grant a namespace it did not create, provided that
namespace is in a tenant it created — an operator-made pin in its own
tenant, for instance. That follows from D-A8's `tenantAdminPower` and
predates this amendment. The creator key confines LIFECYCLE (create,
relabel, delete, list), not sharing; sharing has always been bounded by
the tenant wall instead. Nothing here widens it, and nothing here narrows
it either; if the narrower rule is wanted, it is its own decision with its
own migration for grants already issued.

### 16.5 Invariants (continuing §7 and §15.8)

- **I-A11.1** `created_by_membership_id` is written once, by the create
  route, and never updated. Nothing else in the system writes it.
- **I-A11.2** An application may act on a namespace only where
  `created_by_membership_id` equals its own membership AND the namespace's
  tenant is the `?tenant=` it named AND that tenant is one it created.
  All three, on every one of the four routes. The third clause carries
  D-A6's standing exemption: a cluster seat holding `manage` — the
  RFC-0015 operator seat, never an application — is admitted to any
  tenant by `confinedTenant`, here as everywhere else, and what it
  creates is stamped with its own membership like anyone else's.
- **I-A11.3** An application-created namespace has `owner_membership_id`
  NULL, so no seat gains data rights by the creation itself.
- **I-A11.4** `?tenant=_cluster` is refused on all four routes, as
  everywhere else: the reserved tenant never holds namespace data.
- **I-A11.5** The DELETE is the operator teardown — fan out to every live
  member, keep the pin on partial failure, unpin only on full success —
  and not a second implementation of it.
- **I-A11.6** A namespace carrying a creator is grant-gated on
  `/auth/ticket` for every non-admin seat, though its owner is NULL. An
  ownerless pin with NO creator stays tenant-wide, as before. Every read
  door takes the same rule in the same change, because a rule one door
  enforces is a rule nobody enforces: the `?q=` search, the `?scope=`
  search and the single-namespace record route
  (`GET /api/v1/cluster/namespaces/{ns}`) all answer what a ticket would.
  That last one is a narrowing beyond applications and is deliberate — a
  seat with no grant on a namespace ANOTHER MEMBER owns no longer reads
  its display name, scope and placement either (`peer` and a
  manage-without-admin seat lose that row in the permissions matrix;
  grant-holders keep it).
- **I-A11.8** `scope` is a search key its writer controls, never an
  authorisation fact, and that holds for the `?scope=` SEARCH as much as
  for the lifecycle routes: a pin is answered to an identity bearer only
  when the pin's own `tenant_id` is that bearer's tenant, admins
  included. A create that loses the ownership claim also leaves the
  winner's scope alone — the claim runs before the scope is written. An application may not write a `tenant` key naming
  another tenant (400), the server stamps the correct one on create and
  PATCH, and `bearerOwnsNamespace` and the record route read the pin's
  own `tenant_id` column rather than trusting the blob. Without both
  halves an application could hand a namespace in its own tenant to a
  stranger's admin to relabel or delete, simply by writing their slug
  into its scope.
- **I-A11.9** Deleting a namespace deletes its grants. `statefs_grant`
  carries no foreign key to the pin, so they used to outlive it, and an
  application recreating the same explicit name handed the old grantees
  their access back on a namespace the new creator never shared with
  them — ordinary lifecycle for an application, not a corner case.
- **I-A11.7b** A create writes in one order and only that order: CLAIM,
  then scope, then the display name. The label is last because it is the
  only one of the three whose failure leaves a namespace that still
  works. Putting it earlier (as the round-three fix briefly did) made a
  unique-name collision answer 409 on a pin that was owned but unscoped,
  and since the record and lifecycle routes require the scope to carry
  the caller's own tenant, neither the owner nor the tenant's admin could
  then see or delete it: a namespace only the operator could clear,
  produced by something as ordinary as reusing a conversation name.
- **I-A11.7a** The OPERATOR plane's own create claims the same way, so a
  bearer naming a name an application just claimed is refused rather than
  stamping its tenant and owner over the application's pin — the other
  half of the same race. A bearer is also never handed an
  application-created namespace back by the idempotent-create rule: the
  tenant owns it, so that rule would otherwise answer 200 with the record
  of a namespace the bearer cannot open.
- **I-A11.7** A create CLAIMS a name in ONE statement: tenant, owner and
  creator land together, only where all three are still empty, and the
  statement reports whether this caller took it. Separate stamps let two
  creates naming the same explicit name — one on the application plane,
  one on the operator plane — interleave into a row that was nobody's: a
  creator pointing at an application beside a tenant and owner belonging
  to someone else. A caller that loses the race is refused and has
  overwritten nothing, and no crash can leave a pin claimed by an
  application with no tenant. Any failure after a successful claim UNPINS
  before answering; a display-name collision is the one exception, since
  the namespace itself is genuinely made and genuinely the caller's.

### 16.6 Test plan

Unit oracles drive the REAL mux (§15.10: `r.Pattern` is empty when a
handler is called directly, so a direct call proves nothing about the
closed route table). A kind drill (the script is not in this repository)
proves the end-to-end story against a live rig: an application creates a
namespace, relabels it, grants a member it seated, that member appends and
scans through the ordinary data plane, the application itself is refused
both append and scan, a second application is refused on every route and
never sees the namespace, the operator's own namespace in the same tenant
is out of reach, and the delete leaves it standing.

### 16.7 Open questions (continuing §15.12's numbering)

- **Q15.** Should an application be able to CORDON a namespace it created
  (freeze writes) without gaining durability and index declaration with
  it? **Recommendation:** not yet. Cordon is an incident tool and the
  portal has no use for it; it can be added as one more row if a use
  appears.
- **Q16.** The GET is capped like the tenant namespace list. Should it
  page instead, since an application may eventually hold far more
  namespaces than a tenant has? **Recommendation:** page it when the
  dashboard needs it, and record the cap in the meantime rather than
  pretending the list is complete.

**Status:** ✅ Built on `cluster/app-namespaces` and merged 2026-09-15;
released in v0.5.25.

---

## 17. Amendment — act_as, delegation as a grant on the seat (2026-09-14)

- **Decision:** Proposed 2026-09-14: an application may act as an
  identity it was granted access to, and the identities issued and used
  decide what it may do. Refined the same day: acting as another identity
  is a grant on the application's own identity, not a power every
  application key carries. The contract was revised on that refinement
  and approved in review.
- **Decisions:** D-A12 (act_as).
- **Build:** ✅ built on `cluster/act-as`, merged 2026-09-15 (the change,
  `65e50e79`); released in v0.5.25, whose tag is that merge.

### 17.1 The problem

An application can seat identities, mint their keys, create namespaces and
grant them — and then cannot do any of the work. Every read and write on a
customer's data has to be performed by a process holding that identity's own
key. For an application, that means a background summariser needs a second private
key to store and rotate for every runner it operates, and the portal cannot
show a signed-in person their own conversations without one.

The alternative is not "let the application read everything". The decision
is narrower and better: the application acts **as an identity it
manages**, and gets exactly that identity's grants. Issuing identities and
granting them is the whole control surface.

### 17.2 D-A12 — act.as is a grant on the application's own seat

`POST /auth/token {assertion, tenant: "<slug>", act_as: "<username>"}`, with
optional `caps` (narrow only) and `admin` (see below).

**The grant lives on the seat**, as a column on the application's `_cluster`
membership, default false. Granted and revoked by the OPERATOR alone —
`PATCH /api/v1/tenant/members/{application}?tenant=_cluster {"act_as": true}`
with the cluster credential, and a toggle in the operator console. An
application can never grant it to itself, and no tenant admin can.

This is the first permission in statefs that lives on a SEAT rather than on a
credential, and the reason is worth stating: a capability baked into a key
cannot be withdrawn without destroying the key. The flag is read fresh from
the row on every exchange, never from a token or a claim, so revoking it ends
new exchanges at once — tokens already minted live to their TTL, the standing
revocation lag.

**No re-enrolment.** An application's existing key keeps working;
the day the operator turns the grant on, it can act as its identities.

### 17.3 The refusal order

Every refusal is answerable without revealing anything about the target, so
the application's own eligibility is judged first:

1. The credential must be the application's **own signed assertion**. An api
   key, a password, or a bearer token is refused. This is what makes chaining
   impossible: a token minted by act_as is a JWT, never an assertion, so it
   can never mint a second one.
2. The asserting identity must be of kind `application`, resolved to its own
   `_cluster` seat.
3. That seat's `act_as` must be true.
4. `tenant` is required, is refused for `_cluster`, and must be a tenant this
   application created (D-A3).
5. The target must be an identity this application created or invited, seated
   only in its tenants (D-A6). An unknown username is refused with the SAME
   status and wording as one it did not create.
6. The target must hold a live seat in that tenant.

What the order protects is the TARGET: nothing about an identity is
revealed to an application that may not act as it. Tenant existence is not
protected — an unknown slug answers 404 and a tenant it did not create
answers 403 — exactly as on every other confined route, and only to an
application that already holds the grant.

### 17.4 What the token carries

`sub`, `identity`, `kind`, `tenant`, `tenant_id`, `membership` and `caps` are
the TARGET's, exactly as if it had authenticated itself. Two new claims name
the application: `act` (its username) and `act_membership` (its `_cluster`
seat). Both ride into every ticket minted with the token
(`ticket.Payload.Act`/`ActMembership`) and into the token-issue row, so a
member's log and an audit row always name the identity AND the application.

- `caps`: the ordinary ceiling (`read`, `write`, `own`), narrowed — never
  widened — by an optional `caps` ask. The ADMIN ceiling, which adds
  `manage`, is reached only by asking for `admin: true` on a seat that
  holds it (review of the change, H1: dropping `is_admin` while keeping the admin
  ceiling left an unasked exchange carrying `manage` beside a promise of
  "no admin rights by default" — harmless against today's checks, which all
  pair `manage` with `IsAdmin`, and a trap for the first one that does
  not). A consequence worth naming: that ceiling is the one a password
  login would get, so for a keys-only identity act_as can carry more
  capability than any key that identity holds. The narrowing is the caller's
  to apply, and a background job should apply it.
- `admin`: false unless asked for, and asking for it on a seat that is not an
  admin is REFUSED rather than quietly narrowed — the caller is a program,
  and one that believes it holds admin and does not will discover it halfway
  through the work.
- TTL: the acting-token TTL, 15 minutes. Worth stating plainly, because
  "it expires in 15 minutes" reads as a tighter bound than it is: an
  acting token carrying `own` can, before it expires, mint the target
  identity a durable credential of its own, which outlives both the token
  and a later revocation of the grant. That is not a new power — an
  application holding `enroll.mint` can already register keys onto the
  identities it created — but it means revoking `act.as` ends future
  DELEGATION, not every consequence of past delegation. A background job
  should narrow with `caps` (`read`, or `read,write`), which closes that
  door as well as the obvious ones.

The actor claims are **for the record, never for the gate**: the subject's own
grants are the only thing that opens a namespace.

### 17.5 Invariants (continuing §7, §15.8 and §16.5)

- **I-A12.1** `act_as` is written only by the operator, only on an
  application's `_cluster` seat, and read fresh on every exchange.
- **I-A12.2** An act_as exchange requires the application's own assertion.
  No chaining, ever. An assertion whose credential carries `manage` is
  refused outright, rather than relying on the rule kept elsewhere that an
  application key may hold scopes and never `manage`: D-A6's confinement
  helpers EXEMPT a manage-holding cluster seat, so on this route that rule
  drifting would mean naming any tenant and any identity (review of the change,
  N1).
- **I-A12.7** The token-issue row's `authenticator_id` on an act_as row is
  the APPLICATION's key, beside the target's `identity_id` — accurate, and
  worth naming because a session row a tenant admin reads then shows a
  credential that is not the subject's. Any console offering "revoke this
  key" from a session row must skip rows carrying `act_membership_id`
  (review of the change, N2).
- **I-A12.3** The token's subject is the target identity with its own caps
  and grants; the application holds no data access in its own name, before or
  after.
- **I-A12.4** `act`/`act_membership` ride into tickets and the token-issue
  row, and change no authorization decision.
- **I-A12.5** The audit row keeps the acting application's NAME, not only a
  pointer to its seat: purging the seat must not empty the field that says
  who acted.
- **I-A12.6** D-A6 confinement is unchanged, and its refusals do not
  distinguish "no such identity" from "not yours".

### 17.6 Test plan

Unit oracles drive the real mux; store oracles run against Postgres. The kind
drill (the script is not in this repository) proves the whole
story on a live rig: the grant is off by default, the operator turns it on,
the application acts as an identity it created, that token reads and writes
exactly what the identity was granted and nothing else, caps narrow, admin is
refused where the seat has none, D-A6 refuses in order, no chaining, an api
key and a password are refused, revoking the grant stops the next exchange
while a minted token lives to its TTL, and a ticket minted with the acting
token carries both names.

### 17.7 Open questions (continuing §16.7)

- **Q17.** Should an act_as token be revocable directly (a jti denylist),
  rather than waiting out its 15 minutes? **Recommendation:** not in this
  amendment. It is the same standing revocation lag every other token has,
  and a denylist is its own decision (RFC-0015) that should cover all of
  them at once rather than one kind.
- **Q18.** Should the caps ceiling be the intersection of the target's
  existing keys instead of the seat's own? **Recommendation:** no. A seat
  with no keys at all would then be unusable through act_as, which is
  precisely the runner case act_as exists to serve; the `caps` ask is
  the narrowing tool, and the RFC names the consequence above.

**Status:** ✅ Built on `cluster/act-as` and merged 2026-09-15 (the change,
`65e50e79`); released in v0.5.25.

---

## 18. Amendment — signature verify for an application (2026-09-18)

- **Decision:** Taken 2026-09-18 for an agent sign-in: an
  application needs to know whether a message was signed by one of an
  identity's live registered keys, and must not hold its own copy of what
  "live" means.
- **Decisions:** D-A13 (signature verify).
- **Build:** ✅ built on `identity/verify-route`, merged 2026-09-18 (the change,
  `ce4189d9`); released in v0.5.27 on 2026-09-18.
- **Full contract:** [PERMISSIONS.md §5.3.5](../../cluster/PERMISSIONS.md),
  which is the spec; this section states the shape and does not restate it.

**The route.** `POST /api/v1/tenant/authenticators/verify?tenant=<slug>`
with `{username, message, signature}`, `message` and `signature` each
base64 in either the raw-URL or the standard alphabet. It is one more row in
the closed `clusterSeatRoutes` table, under the existing scope `tenant.read`:
a verify decides nothing about the key, it only answers a question about
bytes, which is a read. No new scope, so no application key is re-enrolled.

**Who may call it.** The operator, a tenant admin seat holding `manage`, or a
confined application holding `tenant.read`. For the application, the
three confinements of this RFC all still apply, unchanged and in the places
that already run them:

- **D-A3** bounds `?tenant=` to a tenant the application created.
- **D-A6** bounds who may be named: `memberOf` runs
  `applicationMayNameIdentity` and the live-seat check, exactly as
  `handleAuthenticators` does, so naming an identity the application did not
  create, or naming one under the wrong tenant, is refused there.
- **D-A7** bounds which key counts, per key: `verifyLiveSignature` applies
  `credentialEntersSeat`, the same mint-binding predicate the exchange
  applies, so a key minted in another tenant family is skipped rather than
  verified. Without it the route could answer `valid: true` about a key
  statefs itself would refuse at `/auth/token`.

An ordinary member, `own` included, is refused before anything about the
named identity is revealed.

**What it answers.** `{"valid": true, "authenticator_id": "<id>", "alg":
"<the matched key's alg>"}` when the signature verifies under any key of that
identity that is live for this seat, and `{"valid": false}` otherwise. A
wrong signature, an expired key, a revoked key, a key bound to another tenant
family, and an identity with no public keys at all are one answer, byte for
byte and status for status. 404 is reserved for "no live seat named that in
this tenant". Malformed input is 400: missing fields, bad base64, a message
over 4096 decoded bytes, a signature that is not 64 bytes. Each is decided from
the request alone before the named identity is looked at, so none of it is an
oracle.

**It verifies bytes only.** No audience, timestamp or nonce semantics: that is
`auth.VerifyAssertion`'s job for the credential exchange, and this route must
not consume the replay guard the exchange shares. Replay protection, if the
caller needs any, is the caller's own. It also **never stamps
`last_used_at`**, because that column means "exchanged at statefs" and a
verify is not an exchange.

Code: `cluster/pkg/api/verify.go` (`handleVerify`, `verifyLiveSignature`,
`decodeBase64Either`). Proof: `cluster/pkg/api/verify_test.go` and the verify
row of `permissions_matrix_test.go`, which also refuses a call that carries
no credential.
